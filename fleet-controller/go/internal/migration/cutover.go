package migration

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// ReadStoreHandoff replays the same ownership proof as execution and recovery.
// Compare the entire request, including the ordered store roster, to the
// transfer we are about to act on. Only rollback can abandon a target release.
func ReadStoreHandoff(ctx context.Context, tx *platformstate.Store, in HandoffRequest, now int64, rollback bool) (MoveState, error) {
	s, err := readHandoff(ctx, tx, in, now, rollback)
	if err == nil && !rollback && in.Diskless && in.ReturnLease != "" {
		step := currentStep(s.Operation)
		if step["status"] != "running" || step["name"] != removeStep && step["name"] != finalStep {
			return MoveState{}, errDisklessWriter
		}
	}
	return s, err
}

func readHandoff(ctx context.Context, tx *platformstate.Store, in HandoffRequest, now int64, rollback bool) (MoveState, error) {
	op, err := tx.Journal.GetOperation(ctx, in.OperationID)
	if err != nil {
		return MoveState{}, err
	}
	s, err := readPlacement(ctx, tx, op, placementRead{handoff: true, targetLost: rollback})
	if err != nil {
		return MoveState{}, err
	}
	if rollback {
		in.ToRelease = s.Request.ToRelease
	}
	if !reflect.DeepEqual(in, s.Request) || in.ClaimStartedAt > now || s.Assignment.State != "quiescing" ||
		s.Transfer == nil || RollingBack(*op) != rollback || !rollback && s.Transfer.RestoredTo != "" {
		return MoveState{}, errMoveScope
	}
	return s, nil
}

func (in HandoffRequest) matchesClaim(op *platformstate.OperationRecord) bool {
	return op.Status == "running" &&
		op.StartedAt != nil && *op.StartedAt == in.ClaimStartedAt && op.CutoverCommittedAt == nil &&
		op.Input["uid"] == in.UID && op.Input["userSlug"] == in.Slug &&
		op.Input["fromGatewayId"] == in.From && op.Input["toGatewayId"] == in.To
}

// PlanSharedCutover projects the validated handoff onto the destination.
func PlanSharedCutover(s MoveState, now int64) (platformstate.GatewayAssignment, []platformstate.AgentStoreRecord, error) {
	in, op := s.Request, s.Operation
	if in.Diskless && in.ReturnLease != "" && !verifiedDisklessCutover(op) {
		return platformstate.GatewayAssignment{}, nil, errDisklessWriter
	}
	epoch := in.Epoch + 1
	stores := slices.Clone(s.stores)
	for i := range stores {
		v := &stores[i]
		v.GatewayID = &in.To
		v.AssignmentEpoch = &epoch
		v.Generation = nil
		if alloc := s.Target.Allocation; alloc != nil {
			v.Generation = &alloc.Generation
			v.AssignmentEpoch = nil
		}
		v.Revision = ""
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

// matchesTransfer checks the persisted receipt, since a normalized task key
// alone does not establish the endpoints or the attempt's claim time.
func (in HandoffRequest) matchesTransfer(task *platformstate.MigrationTransferTask) bool {
	return task != nil && task.Kind == "gateway-rsync-transfer" && task.MigrationID == in.MigrationID &&
		task.Slug == in.Slug && task.SourceGatewayID == in.From && task.TargetGatewayID == in.To &&
		task.StartedAt >= in.ClaimStartedAt
}

func completedTask(task *platformstate.MigrationTransferTask, in HandoffRequest) bool {
	// PostgreSQL binds terminal rsync status to the completion, error and lease fields.
	return in.matchesTransfer(task) && task.Status == "succeeded"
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
		state, err := readHandoff(ctx, tx, in, now, false)
		if err != nil {
			return err
		}
		user, prior, op := state.User, state.Assignment, state.Operation
		if revision != op.Revision {
			return errors.New("migration checkpoint changed")
		}
		if err := in.verifyTransfers(ctx, tx, op, true); err != nil {
			return err
		}
		next, rebound, err := PlanSharedCutover(state, now)
		if err != nil {
			return err
		}
		boundary, err := checkReplayBoundary(ctx, tx, in)
		if err != nil {
			return err
		}
		if in.ReturnInstance != "" {
			if err := requestCheckpoint(ctx, tx, in, now, boundary.runtime); err != nil {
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

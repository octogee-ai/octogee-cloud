package adminapi

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type sourceStep struct{ name, status string }

func sourceSteps(raw []any) (steps []sourceStep, ok bool) {
	for _, v := range raw {
		m, _ := v.(map[string]any)
		st := sourceStep{asString(m["name"]), asString(m["status"])}
		if st.name == "" || st.status == "" {
			return nil, false
		}
		steps = append(steps, st)
	}
	return steps, raw != nil
}

// A failed final copy is recoverable only after one completed flush. A later
// retry may have failed while copying keys, but may not have touched the stores.
func singleFinalCopy(attempts [][]sourceStep) bool {
	found := false
	for _, steps := range attempts {
		if found {
			if len(steps) == 0 {
				return false
			}
			for _, st := range steps {
				if st != (sourceStep{"keys-sync-state", "failed"}) {
					return false
				}
			}
			continue
		}
		if !slices.ContainsFunc(steps, func(st sourceStep) bool { return st.name == "final-sync-state" }) {
			for _, st := range steps {
				if strings.HasPrefix(st.name, "rollback:") && st.status != "done" {
					return false
				}
			}
			continue
		}
		n := len(steps)
		if n < 3 || steps[n-1] != (sourceStep{"final-sync-state", "failed"}) || steps[n-2] != (sourceStep{"flush-source", "done"}) {
			return false
		}
		seen := map[string]bool{"final-sync-state": true}
		for _, st := range steps[:n-1] {
			if seen[st.name] || st.status != "done" || strings.HasPrefix(st.name, "rollback:") {
				return false
			}
			seen[st.name] = true
		}
		if !seen["quiesce-source"] {
			return false
		}
		found = true
	}
	return found
}

func (s *sourceRecovery) rollbackShape(steps []sourceStep, prior [][]sourceStep) bool {
	for _, attempt := range prior {
		handoff, resume := false, false
		for _, st := range attempt {
			if strings.HasPrefix(st.name, "rollback:") && st.status != "done" {
				return false
			}
			handoff = handoff || st.name == "final-sync-state"
			resume = resume || st.name == "rollback:resume-ingress"
		}
		if handoff && !resume {
			return false
		}
	}
	seen := map[string]bool{}
	at := -1
	for i, st := range steps {
		if seen[st.name] {
			return false
		}
		seen[st.name] = true
		if st.name == "rollback:unmount-target" {
			at = i
		}
	}
	if !seen["quiesce-source"] || at < 1 {
		return false
	}
	for _, st := range steps[:at-1] {
		if st.status != "done" || strings.HasPrefix(st.name, "rollback:") {
			return false
		}
	}
	failed := steps[at-1]
	s.failedQuiesce = failed.name == "quiesce-source"
	if failed.status != "failed" || !s.failedQuiesce && failed.name != "flush-source" {
		return false
	}
	s.unconfirmed = steps[at].status == "failed"
	if s.unconfirmed {
		return len(steps) == at+1
	}
	return steps[at].status == "done" && len(steps) == at+2 && steps[at+1].name == "rollback:resume-ingress" && (steps[at+1].status == "done" || steps[at+1].status == "failed")
}

func (s *sourceRecovery) targetEmpty(ctx context.Context, tx *platformstate.Store) error {
	rt, err := tx.FleetRegistry.Get(ctx, s.to)
	if err != nil {
		return err
	}
	now := s.deps.Now().UnixMilli()
	if rt == nil || rollbackNumber(rt.Heartbeat["lastHeartbeatAt"]) < max(0, now-180000) || rollbackNumber(rt.Heartbeat["lastHeartbeatAt"]) > now {
		return sourceConflict(s.uid, "rollback-not-proven", "target heartbeat unavailable")
	}
	for _, field := range []string{"mountedCustomers", "migratingIn"} {
		rows, _ := rt.Heartbeat[field].([]any)
		if slices.Contains(rows, any(s.slug)) {
			return sourceChanged(s.uid, "target reports user mounted")
		}
	}
	return nil
}

func (s *sourceRecovery) proveRollback(ctx context.Context, tx *platformstate.Store) error {
	op := s.move
	refused := sourceConflict(s.uid, "rollback-not-proven", "move journal does not prove an intact source before cutover")
	if op.CutoverCommittedAt != nil || op.UserMigrationV2 != nil || op.SourceTransferExecution != nil || op.CancellationRequestedAt != nil ||
		op.Input["recoverSourceOnly"] == true || s.assignment.SharedSurgeForwardRecovery != nil {
		return refused
	}
	steps, valid := sourceSteps(op.Steps)
	var attempts [][]sourceStep
	recorded := false
	for i, v := range op.AttemptHistory {
		m, _ := v.(map[string]any)
		a, _ := m["steps"].([]any)
		prior, ok := sourceSteps(a)
		if !ok {
			return refused
		}
		if i == len(op.AttemptHistory)-1 && op.Attempts != nil && op.StartedAt != nil && rollbackNumber(m["attempt"]) == int64(*op.Attempts) && rollbackNumber(m["startedAt"]) == *op.StartedAt {
			recorded = true
			if !s.finalCopy {
				continue
			}
		}
		attempts = append(attempts, prior)
	}
	if !s.finalCopy {
		if !valid || !s.rollbackShape(steps, attempts) {
			return refused
		}
		return nil
	}
	if !recorded && len(steps) > 0 {
		attempts = append(attempts, steps)
	}
	h := op.SchedulerHandoff
	f, _ := h["forwardRecovery"].(map[string]any)
	if rollbackNumber(f["schemaVersion"]) != 1 || f["phase"] != "source-flushed" || rollbackNumber(f["sourceEpoch"]) != int64(s.epoch) ||
		f["sourceReconcile"] != nil || f["offlineSourceRecovery"] != nil || f["sharedTargetImportHold"] != nil ||
		h["uid"] != s.uid || h["slug"] != s.slug || h["fromGatewayId"] != s.from || h["toGatewayId"] != s.to ||
		h["stageAfterCutover"] != nil || h["sourceRecovery"] != nil || op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased ||
		!singleFinalCopy(attempts) {
		return refused
	}
	if s.root == nil || s.root.DesiredStatus == "paused" || s.root.DesiredStatus == "retired" {
		return nil
	}
	target, err := tx.Gateways.GetRoot(ctx, s.to)
	if err != nil {
		return err
	}
	if s.root.GatewayClass != "shared" || target == nil || target.GatewayClass != "shared" {
		return refused
	}
	return s.targetEmpty(ctx, tx)
}

func (s *sourceRecovery) gatewayFailure(id string, err error) error {
	status, code := 503, "source-resume-failed"
	if id == s.to {
		code = "target-discard-failed"
	}
	var answered *surge.SchedulerError
	if errors.As(err, &answered) {
		status = 502
	}
	return &HTTPRefusalError{Status: status, Body: map[string]any{"code": code, "error": "gateway did not confirm the recovery step", "uid": s.uid, "gatewayId": id, "failedMoveId": s.op}}
}

func (s *sourceRecovery) sourceHome(ctx context.Context) (bool, error) {
	var keys, files bool
	for _, mode := range []string{"keys", "pre"} {
		reply, err := s.invoke(ctx, s.from, "export-paths", map[string]any{"mode": mode})
		var e *surge.SchedulerError
		if errors.As(err, &e) && e.Status == 404 && e.Code == "no export paths" {
			continue
		}
		sources, ok := reply["sources"].([]any)
		if err != nil || !ok {
			return false, s.gatewayFailure(s.from, err)
		}
		if mode == "pre" {
			files = len(sources) > 0
			continue
		}
		for _, raw := range sources {
			m, _ := raw.(map[string]any)
			keys = keys || m["path"] == "customer-keys/"+s.slug
		}
	}
	if keys != files {
		return false, sourceChanged(s.uid, "source holds only part of the user home")
	}
	return keys, nil
}

func (s *sourceRecovery) discard(ctx context.Context) error {
	for _, mode := range []string{"keys", "pre", "final"} {
		ack, err := s.invoke(ctx, s.to, "abort-rsync-import", map[string]any{"mode": mode, "rpcPhase": "abort-rsync-import"})
		if err != nil || ack["imported"] != false {
			return s.gatewayFailure(s.to, err)
		}
	}
	ack, err := s.invoke(ctx, s.to, "unmount", map[string]any{})
	if _, ok := ack["unmounted"].(bool); err != nil || !ok {
		return s.gatewayFailure(s.to, err)
	}
	if s.unconfirmed {
		return s.targetEmpty(ctx, s.deps.Store)
	}
	return nil
}

func (s *sourceRecovery) recheck(ctx context.Context, tx *platformstate.Store) (*sourceRecovery, error) {
	current := &sourceRecovery{deps: s.deps}
	if err := current.load(ctx, tx, s.uid, "restore"); err != nil {
		return nil, err
	}
	if current.sourceKey != s.sourceKey || current.finalCopy != s.finalCopy || current.unconfirmed != s.unconfirmed || current.failedQuiesce != s.failedQuiesce {
		return nil, sourceChanged(s.uid, "source assignment or rollback changed during recovery")
	}
	return current, nil
}
func (s *sourceRecovery) endPending(ctx context.Context) error {
	return s.deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "stranded-source.end-pending"}, func(tx *platformstate.Store) error {
		current, err := s.recheck(ctx, tx)
		if err != nil {
			return err
		}
		if current.move.Status != "pending" {
			return sourceChanged(s.uid, "pending move has changed")
		}
		now := s.deps.Now().UnixMilli()
		return tx.Journal.PatchOperation(ctx, s.op, map[string]any{
			"status": "failed", "completedAt": now, "expireAt": now + 30*86400000, "rolledBack": false, "error": ptrStringValue(current.move.Error) + " ended by restore-serving",
			"nextAttemptAt": nil, "waitingOn": nil, "queuedAt": nil,
		}, &platformstate.OperationFence{Revision: current.move.Revision, Statuses: []string{"pending"}, HasStartedAt: true})
	})
}

func (s *sourceRecovery) carryCustody(ctx context.Context, tx *platformstate.Store, next int) error {
	stores, err := tx.AgentStores.List(ctx, s.uid)
	if err != nil {
		return err
	}
	patch := map[string]any{}
	for key, cp := range map[string]map[string]any{"workspaceCheckpoint": s.user.WorkspaceCheckpoint, "scheduleCheckpoint": s.user.ScheduleCheckpoint} {
		if cp["gatewayId"] == s.from && rollbackNumber(cp["assignmentEpoch"]) == int64(s.epoch) {
			bound := maps.Clone(cp)
			bound["assignmentEpoch"] = next
			patch[key] = bound
		}
	}
	if len(patch) > 0 {
		if err := tx.Users.Patch(ctx, s.uid, patch, &platformstate.UserFence{Revision: s.user.Revision}); err != nil {
			return err
		}
	}
	if l := s.user.ActivationLease; l["sourceGatewayId"] == s.from && rollbackNumber(l["sourceAssignmentEpoch"]) == int64(s.epoch) {
		id, gen := asString(l["leaseId"]), int(rollbackNumber(l["generation"]))
		lease := maps.Clone(l)
		lease["sourceAssignmentEpoch"] = next
		if err := tx.Users.SetActivationLease(ctx, s.uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &id, HasGeneration: true, Generation: &gen, Statuses: []string{asString(l["status"])}}); err != nil {
			return err
		}
	}
	for _, store := range stores {
		if ptrStringValue(store.GatewayID) == s.from && store.AssignmentEpoch != nil && *store.AssignmentEpoch == s.epoch {
			store.AssignmentEpoch = &next
			if err := tx.AgentStores.Put(ctx, s.uid, store); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *sourceRecovery) restore(ctx context.Context, auditID string) (map[string]any, MutationClassification, error) {
	var class MutationClassification
	err := s.deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "stranded-source.recheck", ReadOnly: true}, func(tx *platformstate.Store) error {
		current, err := s.recheck(ctx, tx)
		if err != nil {
			return err
		}
		if current.move.Status != s.move.Status {
			return sourceChanged(s.uid, "move state changed before recovery")
		}
		return nil
	})
	if err != nil {
		return nil, class, err
	}
	home := true
	if s.finalCopy {
		home, err = s.sourceHome(ctx)
		if err != nil {
			return nil, class, err
		}
		if s.move.Status == "pending" {
			if err = s.endPending(ctx); err != nil {
				return nil, class, err
			}
		}
	}
	if s.unconfirmed || s.finalCopy {
		if err := s.discard(ctx); err != nil {
			return nil, class, err
		}
	}
	ingress := "remounts-from-durable-state"
	if home {
		ack, err := s.invoke(ctx, s.from, "resume", map[string]any{})
		if err != nil || ack["resumed"] != true {
			return nil, class, s.gatewayFailure(s.from, err)
		}
		ingress = "resumed"
	}
	schedules := s.restoreSchedules(ctx, !home)
	if schedules == "unknown" {
		schedules = false
	} else if schedules == "none" && s.failedQuiesce {
		schedules = "unknown"
	}
	var draining bool
	var newEpoch any
	err = s.deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "stranded-source.restore-serving"}, func(tx *platformstate.Store) error {
		current, err := s.recheck(ctx, tx)
		if err != nil {
			return err
		}
		if current.move.Status != "failed" {
			return sourceConflict(s.uid, "migration-in-flight", "move became active")
		}
		draining = current.root.DesiredStatus == "draining"
		newEpoch = nil
		patch := map[string]any{"state": "serving", "updatedByOperationId": s.op, "updatedAt": max(s.deps.Now().UnixMilli(), s.updated+1)}
		if draining && current.root.GatewayClass == "shared" {
			newEpoch = s.epoch + 1
			patch["epoch"] = newEpoch
			if err := current.carryCustody(ctx, tx, s.epoch+1); err != nil {
				return err
			}
		}
		if err := tx.Gateways.PatchAssignment(ctx, s.from, s.uid, patch, &platformstate.GatewayAssignmentFence{Revision: current.assignment.Revision, Epoch: &s.epoch, UpdatedAt: &s.updated, States: []string{"quiescing"}}); err != nil {
			return err
		}
		if marker := current.user.Fences.Migration; marker != nil {
			return tx.Users.SetFence(ctx, s.uid, "migration", nil, marker)
		}
		return nil
	})
	if err != nil {
		return nil, class, err
	}
	result := map[string]any{"uid": s.uid, "slug": s.slug, "gatewayId": s.from, "failedMoveId": s.op, "operationId": auditID, "targetGatewayId": s.to, "state": "serving", "schedulesRestored": schedules, "sourceDraining": draining, "newMoveEpoch": newEpoch, "sourceIngress": ingress, "endedPendingMove": s.move.Status == "pending"}
	if schedules == false || schedules == "unknown" || draining {
		class = MutationClassification{Outcome: "partial", Partial: map[string]any{"summary": "source serving with pending schedule or placement work", "details": fields(result, "schedulesRestored", "sourceDraining", "newMoveEpoch")}}
	}
	return result, class, nil
}

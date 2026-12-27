package controller

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Shared may have already reconciled away the user. Its previous outbound
// retirement remains valid for migration replay and must not be overwritten.
func (d *deploymentReconciler) confirmReturnedEviction(ctx context.Context, op platformstate.OperationRecord, j *platformstate.UserDeletionJob, cause error) error {
	var conflict *surge.SchedulerError
	gateway := value(j.CurrentGatewayID)
	if !strings.HasPrefix(gateway, "shared-") || !errors.As(cause, &conflict) || conflict.Status != http.StatusConflict || conflict.Code != "migration import busy or held" {
		return cause
	}
	pod, err := d.movePod(ctx, gateway)
	if err != nil {
		return err
	}
	if j.DeletionID != op.Input["deletionId"] || value(j.UID) != op.Input["uid"] {
		return errDeletionChanged
	}
	proof, err := d.sharedEvictionProof(ctx, d.store, op, pod)
	if err != nil {
		return err
	}
	if err := d.surge.ConfirmSharedEviction(ctx, pod, gateway, op.ID, value(j.Slug), proof); err != nil {
		return err
	}
	current, err := d.movePod(ctx, gateway)
	if err != nil {
		return err
	}
	if current != pod {
		return errDeletionChanged
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.confirm-shared-eviction"}, func(tx *platformstate.Store) error {
		checked, err := d.sharedEvictionProof(ctx, tx, op, pod)
		if err != nil {
			return err
		}
		if checked != proof {
			return errDeletionChanged
		}
		step := map[string]any{"name": "unmount-gateway", "status": "done", "gatewayId": gateway, "suspension": proof}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"steps": []any{step}, "lastProgressAt": d.now().UnixMilli()}, opFence(op))
	})
}

func (d *deploymentReconciler) sharedEvictionProof(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, pod surge.SurgePod) (surge.SuspensionProof, error) {
	var none surge.SuspensionProof
	claim, err := readDeletionClaim(ctx, tx, op, d.now().UnixMilli())
	if err != nil {
		return none, err
	}
	j := claim.job
	uid, slug, gateway := value(j.UID), value(j.Slug), value(j.CurrentGatewayID)
	if op.Kind != "suspend-user" || op.Status != "running" || len(op.Steps) != 0 || j.Status != "suspending" || j.CleanupContext == nil || uid == "" || slug == "" || !strings.HasPrefix(gateway, "shared-") || pod.UID == "" || !pod.Ready || pod.Terminating || pod.CrashLooping {
		return none, errDeletionChanged
	}
	root, err := tx.Gateways.GetRoot(ctx, gateway)
	if err != nil {
		return none, err
	}
	if root == nil || root.GatewayClass != "shared" || root.DesiredStatus != "running" || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
		return none, errDeletionChanged
	}
	moves, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"succeeded"})
	if err != nil {
		return none, err
	}
	// The pod keeps the receipt of the last departure only, and confirms the
	// proof against it. Suspension retires the owner's computers afterwards.
	var out, back platformstate.OperationRecord
	for _, m := range moves {
		if m.CompletedAt == nil {
			continue
		}
		if m.Input["fromGatewayId"] == gateway && m.Output["sourcePodUid"] == pod.UID && (out.CompletedAt == nil || *m.CompletedAt > *out.CompletedAt) {
			out = m
		}
		if m.Input["toGatewayId"] == gateway && nestedMap(m.Output, "targetEndpoint")["uid"] == pod.UID && (back.CompletedAt == nil || *m.CompletedAt > *back.CompletedAt) {
			back = m
		}
	}
	if !completedEvictionMove(out, uid, slug) || !completedEvictionMove(back, uid, slug) ||
		*out.CompletedAt > *back.StartedAt || *back.CompletedAt > j.RequestedAt {
		return none, errDeletionChanged
	}
	active, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"running", "pending"})
	if err != nil {
		return none, err
	}
	for _, other := range active {
		if other.ID == op.ID {
			continue
		}
		if other.ID != value(j.ErasureOperationID) || other.Status != "pending" || other.Kind != "erase-user" || other.Input["deletionId"] != j.DeletionID {
			return none, errDeletionChanged
		}
	}
	tasks, err := tx.MigrationTasks.ListByStatus(ctx, []string{"running", "pending"})
	if err != nil {
		return none, err
	}
	for _, task := range tasks {
		if task.Slug == slug {
			return none, errDeletionChanged
		}
	}
	return surge.SuspensionProof{UID: uid, DeletionID: j.DeletionID, PodUID: pod.UID, RetiredMigrationID: "mig-" + out.ID, ReturnedMigrationID: "mig-" + back.ID}, nil
}

func completedEvictionMove(m platformstate.OperationRecord, uid, slug string) bool {
	from, to := textField(m.Input, "fromGatewayId"), textField(m.Input, "toGatewayId")
	return from != "" && to != "" && from != to && m.ID != "" && m.Kind == "migrate-user" && m.Status == "succeeded" && m.SupersededBy == nil && m.CancelledByDeletionID == nil && m.CancellationRequestedAt == nil &&
		m.RolledBack != nil && !*m.RolledBack && m.StartedAt != nil && *m.StartedAt > 0 && m.CutoverCommittedAt != nil && *m.CutoverCommittedAt >= *m.StartedAt && m.CompletedAt != nil && *m.CompletedAt >= *m.CutoverCommittedAt &&
		m.SchedulerHandoffReleased != nil && *m.SchedulerHandoffReleased && m.SchedulerHandoffLost == nil && m.SchedulerHandoffReleasedAt != nil && *m.SchedulerHandoffReleasedAt == *m.CompletedAt &&
		m.Input["uid"] == uid && m.Input["userSlug"] == slug && value(m.GatewayID) == to && m.Output["sharedMoveVersion"] == "1" &&
		m.SchedulerHandoff["uid"] == uid && m.SchedulerHandoff["slug"] == slug && m.SchedulerHandoff["fromGatewayId"] == from && m.SchedulerHandoff["toGatewayId"] == to &&
		hasUnmountSource(m.Steps)
}

func hasUnmountSource(steps []any) bool {
	if len(steps) == 0 {
		return false
	}
	last, _ := steps[len(steps)-1].(map[string]any)
	return last["name"] == "unmount-source" && last["status"] == "done"
}

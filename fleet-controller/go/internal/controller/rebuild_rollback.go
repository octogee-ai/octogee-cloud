package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type rollbackRun struct {
	d  *deploymentReconciler
	op platformstate.OperationRecord
	*adminapi.RollbackScope
}

func (r *rollbackRun) tx(ctx context.Context, action func(*platformstate.Store) error) error {
	return r.d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "durable-rebuild.rollback", ReadOnly: action == nil}, func(tx *platformstate.Store) error {
		s, err := adminapi.ReadRollback(ctx, tx, r.op.ID, true)
		if err != nil {
			return err
		}
		if s.Op.Revision != r.op.Revision || s.Op.Status != r.op.Status || !reflect.DeepEqual(s.Op.StartedAt, r.op.StartedAt) {
			return errRebuildOwner
		}
		r.RollbackScope = s
		if action != nil {
			return action(tx)
		}
		return nil
	})
}
func (r *rollbackRun) current(ctx context.Context) error { return r.tx(ctx, nil) }
func (r *rollbackRun) observe(ctx context.Context, g adminapi.RollbackGuest, role string) (*compute.VmDescription, error) {
	verifier, ok := r.d.vm.(diskVerifier)
	if !ok {
		return nil, errRebuildOwner
	}
	id := g.Root.GatewayID
	read := func() (*compute.VmDescription, error) {
		return operateFencedVM(ctx, r.d.vm, *g.Root, *g.Runtime, "observe", nil, r.RestartFence(id))
	}
	before, err := read()
	if err != nil {
		return nil, err
	}
	disks, err := verifier.VerifiedGuestDisks(ctx, *before, r.User.UID, id)
	if err != nil {
		return nil, err
	}
	home := nestedMap(nestedMap(r.Op.RestoreAttempt, "durableRebuildHomePromotion"), role+"Home")
	if disks.Home["source"] != home["source"] || disks.Home["id"] != r.Disks[role+"HomeDiskId"] || disks.BootDiskID != r.BootDiskID(role) {
		return nil, errRebuildOwner
	}
	after, err := read()
	if err != nil {
		return nil, err
	}
	if before.Status != after.Status || before.LastStartTimestamp != after.LastStartTimestamp || before.InternalIP != after.InternalIP {
		return nil, errRebuildOwner
	}
	return after, nil
}
func (r *rollbackRun) stopped(ctx context.Context) error {
	target, err := r.observe(ctx, r.Target, "target")
	if err != nil {
		return err
	}
	if target.Status != "TERMINATED" {
		return errRebuildOwner
	}
	return r.current(ctx)
}
func rollbackStepName(phase string) string {
	switch phase {
	case "armed":
		return "exclude-target"
	case "target-excluded":
		return "resume-source-scheduler"
	case "scheduler-resumed":
		return "resume-source-ingress"
	case "ingress-resumed":
		return "verify-source"
	default:
		return ""
	}
}

func rollbackTransitionSteps(existing []any, fromPhase, toPhase string, at int64) []any {
	prevName := rollbackStepName(fromPhase)
	if toPhase == "complete" {
		return stepTransition(existing, prevName, "", false, true, true, at)
	}
	return stepTransition(existing, prevName, rollbackStepName(toPhase), false, false, false, at)
}

func (r *rollbackRun) advance(ctx context.Context, tx *platformstate.Store, phase string) error {
	now := r.d.now().UnixMilli()
	receipt := maps.Clone(r.Receipt)
	receipt["phase"] = phase
	recovery := maps.Clone(r.Op.SourceRuntimeRecovery)
	recovery["parkedRollback"] = receipt
	patch := map[string]any{"sourceRuntimeRecovery": recovery, "lastProgressAt": now}
	if steps := rollbackTransitionSteps(r.Op.Steps, r.Phase, phase, now); steps != nil {
		patch["steps"] = steps
	}
	if phase == "target-excluded" {
		receipt["targetExclusion"] = map[string]any{"instanceId": r.Target.Runtime.VM["instanceId"], "bootDiskId": r.Disks["targetBootDiskId"], "homeDiskId": r.Disks["targetHomeDiskId"], "status": "TERMINATED", "observedAt": now}
	} else if phase == "complete" {
		patch["completedAt"], patch["status"], patch["rolledBack"], patch["schedulerHandoffReleased"], patch["schedulerHandoffReleasedAt"] = now, "failed", true, true, now
		patch["error"] = "durable rebuild rolled back to the original serving Builder"
		patch["output"] = map[string]any{"durableRebuildRollbackCompleted": true}
	}
	return tx.Journal.PatchOperation(ctx, r.Op.ID, patch, opFence(*r.Op))
}
func (r *rollbackRun) sourceExcluded(ctx context.Context) error {
	source, err := r.observe(ctx, r.Source, "source")
	if err != nil {
		if gone := r.sourceGone(ctx); gone != nil {
			return fmt.Errorf("%w: %w", gone, err)
		}
		return nil
	}
	if source.Status != "TERMINATED" {
		return errRebuildOwner
	}
	return nil
}
func (r *rollbackRun) exclude(ctx context.Context) error {
	if err := r.sourceExcluded(ctx); err != nil {
		return err
	}
	target, err := r.observe(ctx, r.Target, "target")
	if err != nil {
		return err
	}
	if target.Status != "TERMINATED" {
		check := func(ctx context.Context) error {
			if err := r.current(ctx); err != nil {
				return err
			}
			return r.sourceExcluded(ctx)
		}
		g := r.Target
		if _, err = operateFencedVM(ctx, r.d.vm, *g.Root, *g.Runtime, "stop", check, r.RestartFence(g.Root.GatewayID)); err != nil {
			return err
		}
	}
	if err = r.stopped(ctx); err != nil {
		return err
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		a, b := r.Source.Assignment, r.Target.Assignment
		at := r.d.now().UnixMilli()
		if err := tx.Gateways.DeleteAssignment(ctx, b.GatewayID, b.UID, &platformstate.GatewayAssignmentFence{Revision: b.Revision, Epoch: &b.Epoch, States: []string{"migrating"}}); err != nil {
			return err
		}
		if err := tx.Gateways.PatchAssignment(ctx, a.GatewayID, a.UID, map[string]any{"state": "serving", "updatedAt": at}, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, States: []string{"quiescing"}}); err != nil {
			return err
		}
		if err := tx.Gateways.PatchRoot(ctx, a.GatewayID, map[string]any{"desiredStatus": "running", "updatedAt": at, "updatedBy": r.Op.ID}, &platformstate.GatewayRootFence{Revision: r.Source.Root.Revision}); err != nil {
			return err
		}
		state, instance := maps.Clone(r.Target.Runtime.VM), maps.Clone(r.Target.Runtime.VMInstance)
		state["status"], state["stopReason"], state["updatedAt"], instance["replicas"] = "TERMINATED", "operator", at, 0
		if err := tx.FleetRegistry.Patch(ctx, b.GatewayID, map[string]any{"vm": state, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: r.Target.Runtime.Revision}); err != nil {
			return err
		}
		return r.advance(ctx, tx, "target-excluded")
	})
}

func (r *rollbackRun) boot(ctx context.Context) (*compute.VmDescription, error) {
	if err := r.stopped(ctx); err != nil {
		return nil, err
	}
	// A lost registry write leaves an attached home on the replacement.
	// Let createFirstVM verify the inventory and attached disks first.
	// Its pre-create callback still requires the original name and home free.
	if r.Phase == "target-excluded" && r.Receipt["sourceRecreation"] != nil && r.Recreated() == nil {
		return nil, r.recreate(ctx)
	}
	original, err := r.observe(ctx, r.Source, "source")
	if err != nil {
		if lost := r.recreatedLost(ctx); lost != nil {
			return nil, fmt.Errorf("%w: %w", lost, err)
		}
		if r.Phase != "target-excluded" {
			return nil, err
		}
		if gone := r.sourceGone(ctx); gone != nil {
			return nil, fmt.Errorf("%w: %w", gone, err)
		}
		return nil, r.recreate(ctx)
	}
	if original.Status == "TERMINATED" && r.Phase == "target-excluded" {
		g := r.Source
		if _, err = operateFencedVM(ctx, r.d.vm, *g.Root, *g.Runtime, "start", r.stopped, r.RestartFence(g.Root.GatewayID)); err != nil {
			return nil, err
		}
		original, err = r.observe(ctx, r.Source, "source")
		if err != nil {
			return nil, err
		}
	}
	started, err := time.Parse(time.RFC3339Nano, original.LastStartTimestamp)
	if err != nil || original.Status != "RUNNING" || started.UnixMilli() < number(nestedMap(r.Receipt, "targetExclusion")["observedAt"]) || !net.ParseIP(original.InternalIP).IsPrivate() {
		return nil, errRebuildOwner
	}
	if err = r.stopped(ctx); err != nil {
		return nil, err
	}
	rt := r.Source.Runtime
	if rt.VM["status"] != "RUNNING" || number(rt.VM["startedAt"]) != started.UnixMilli() || rt.VM["internalIp"] != original.InternalIP {
		if r.Phase != "target-excluded" {
			return nil, errRebuildOwner
		}
		if err = r.d.recordVM(ctx, *r.Source.Root, original, "start"); err != nil {
			return nil, err
		}
		return nil, nil
	}
	if !r.verified(original) {
		return nil, rebuildAck("original guest changed after restart")
	}
	return original, nil
}
func (r *rollbackRun) verified(vm *compute.VmDescription) bool {
	g := r.Source
	mounted, ok := g.Runtime.Heartbeat["mountedCustomers"].([]any)
	start, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
	return err == nil && vm.Status == "RUNNING" && vm.InternalIP == g.Runtime.VM["internalIp"] && number(g.Runtime.VM["startedAt"]) == start.UnixMilli() && number(g.Runtime.Heartbeat["startedAt"]) >= start.UnixMilli() && ok && len(mounted) == 1 && mounted[0] == *r.User.Slug && adminapi.GuestInstalled(*g.Root, g.Runtime, g.Release.Payload, r.d.now().UnixMilli())
}
func (r *rollbackRun) finish(ctx context.Context, tx *platformstate.Store) error {
	uid := r.User.UID
	for _, g := range []adminapi.RollbackGuest{r.Source, r.Target} {
		if err := tx.Gateways.CompareAndSetRuntimeRestartFence(ctx, g.Root.GatewayID, r.RestartFence(g.Root.GatewayID), nil); err != nil {
			return err
		}
	}
	for name, fence := range map[string]map[string]any{"computerRecovery": r.User.Fences.ComputerRecovery, "migration": r.User.Fences.Migration} {
		if err := tx.Users.SetFence(ctx, uid, name, platformstate.Clear, fence); err != nil {
			return err
		}
	}
	if l := maps.Clone(r.User.ActivationLease); l != nil {
		l["recoveryReadyAt"] = r.d.now().UnixMilli()
		a := r.Source.Root.Allocation
		if err := tx.Users.SetActivationLease(ctx, uid, l, platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &a.LeaseID, HasGeneration: true, Generation: &a.Generation, Statuses: []string{"active"}}); err != nil {
			return err
		}
	}
	return r.advance(ctx, tx, "complete")
}
func (d *deploymentReconciler) rollbackRebuild(ctx context.Context, op platformstate.OperationRecord) error {
	r := rollbackRun{d: d, op: op}
	if op.Status == "pending" {
		return r.tx(ctx, func(tx *platformstate.Store) error {
			now := d.now().UnixMilli()
			patch := map[string]any{"status": "running", "startedAt": now, "lastProgressAt": now, "nextAttemptAt": platformstate.Clear}
			if steps := rebuildResumeSteps(r.Op.Steps, rollbackStepName(r.Phase), now); steps != nil {
				patch["steps"] = steps
			}
			return tx.Journal.PatchOperation(ctx, op.ID, patch, opFence(op))
		})
	}
	if err := r.current(ctx); err != nil {
		return err
	}
	if r.Phase == "armed" {
		return r.exclude(ctx)
	}
	if d.surge == nil {
		return errRebuildOwner
	}
	vm, err := r.boot(ctx)
	if err != nil || vm == nil {
		return err
	}
	endpoint := surge.MoveEndpoint{GatewayID: r.Source.Root.GatewayID, MigrationID: "mig-" + op.ID, Slug: *r.User.Slug, Pod: surge.SurgePod{UID: vm.ID, PodIP: vm.InternalIP}}
	action, next := "scheduler", "scheduler-resumed"
	body := map[string]any{}
	switch r.Phase {
	case "target-excluded":
		body["phase"] = "resume"
	case "scheduler-resumed":
		action, next = "resume", "ingress-resumed"
	case "ingress-resumed":
		action, next = "verify", "complete"
	default:
		return errRebuildOwner
	}
	ack, err := d.surge.RebuildRequest(ctx, endpoint, action, body, 90*time.Second)
	if err != nil {
		return err
	}
	if action == "scheduler" {
		if ack["operationId"] != endpoint.MigrationID || ack["phase"] != "resume" || ack["drained"] != true {
			return rebuildAck("original scheduler resume")
		}
	} else if ack["slug"] != endpoint.Slug || ack["migrationId"] != endpoint.MigrationID || action == "verify" && ack["ready"] != true || action == "resume" && ack["resumed"] != true {
		return rebuildAck("original guest " + action)
	}
	if err = r.stopped(ctx); err != nil {
		return err
	}
	after, err := r.observe(ctx, r.Source, "source")
	if err != nil {
		return err
	}
	if after.InternalIP != vm.InternalIP || after.LastStartTimestamp != vm.LastStartTimestamp || after.Status != "RUNNING" {
		return errRebuildOwner
	}
	return r.tx(ctx, func(tx *platformstate.Store) error {
		if !r.verified(after) {
			return errRebuildOwner
		}
		if next == "complete" {
			return r.finish(ctx, tx)
		}
		return r.advance(ctx, tx, next)
	})
}

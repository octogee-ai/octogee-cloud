package migration

import (
	"context"
	"errors"
	"maps"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

const (
	retireNativeStep = "retire-source-scheduler"
	parkNativeStep   = "park-native-computer"
)

var errAwaitingCheckpoint = errors.New("waiting for native writer checkpoint")

func requestCheckpoint(ctx context.Context, tx *platformstate.Store, in HandoffRequest, now int64) error {
	rt, err := tx.FleetRegistry.Get(ctx, in.From)
	if err != nil {
		return err
	}
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VM["instanceId"] != in.ReturnInstance || rt.VM["status"] != "RUNNING" || rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMBootRecovery != nil || rt.VMStopOnPark != nil {
		return errors.New("native checkpoint already held or guest changed")
	}
	home := map[string]any{}
	maps.Copy(home, rt.VMHome)
	home["returnOperationId"], home["checkpointRequestedAt"], home["parkRequestedAt"] = in.OperationID, now, now
	return tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &in.ReturnInstance})
}

func (m *moveSession) nativeTransition(ctx context.Context, tx *platformstate.Store, next string, fields map[string]any, now int64) error {
	if m.Operation.CutoverCommittedAt == nil {
		return nil
	}
	in := m.Request
	rt, err := tx.FleetRegistry.Get(ctx, in.From)
	if err != nil {
		return err
	}
	refuse := errors.New("native checkpoint authority changed")
	if rt == nil || rt.VM["instanceId"] != in.ReturnInstance || m.Assignment.GatewayID != in.To || m.Assignment.State != "serving" || m.Assignment.Epoch != in.Epoch+1 || m.User.Gateway.GatewayID != in.To {
		return refuse
	}
	home := maps.Clone(rt.VMHome)
	last, _ := home["lastCheckpoint"].(map[string]any)
	completed, ok := last["completedAt"].(float64)
	requested := float64(*m.Operation.CutoverCommittedAt)
	if !ok || completed < requested || last["instanceId"] != in.ReturnInstance || home["checkpointAcknowledgedAt"] != requested {
		return errAwaitingCheckpoint
	}
	fence := &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &in.ReturnInstance}
	if next == retireNativeStep {
		if home["returnOperationId"] != in.OperationID || home["checkpointRequestedAt"] != requested || home["parkRequestedAt"] != requested || m.MoveState.Source.DesiredStatus != "running" {
			return refuse
		}
		for _, key := range []string{"returnOperationId", "checkpointRequestedAt", "parkRequestedAt"} {
			delete(home, key)
		}
		return tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vmHome": home}, fence)
	}
	if home["returnOperationId"] != nil || home["checkpointRequestedAt"] != nil || home["parkRequestedAt"] != nil {
		return refuse
	}
	if next == restoreStep {
		if m.phase != parkNativeStep || m.MoveState.Source.DesiredStatus != "running" || rt.VMInstance == nil {
			return refuse
		}
		instance := maps.Clone(rt.VMInstance)
		instance["replicas"] = 0
		vm := maps.Clone(rt.VM)
		vm["status"], vm["updatedAt"], vm["stopReason"] = "SUSPENDED", now, "idle"
		if err := tx.Gateways.PatchRoot(ctx, in.From, map[string]any{"desiredStatus": "paused", "updatedAt": now, "updatedBy": in.OperationID}, &platformstate.GatewayRootFence{Revision: m.MoveState.Source.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, in.From, map[string]any{"vm": vm, "vmInstance": instance}, fence); err != nil {
			return err
		}
		out := maps.Clone(m.Operation.Output)
		out["nativeSourcePark"] = map[string]any{"parked": "suspended"}
		fields["output"] = out
	}
	if next == cleanupStep || next == "" {
		if m.MoveState.Source.DesiredStatus != "paused" || m.MoveState.Source.UpdatedBy != in.OperationID || rt.VM["status"] != "SUSPENDED" {
			return refuse
		}
		if next == "" {
			fields["schedulerHandoffReleased"] = true
		}
	}
	return nil
}

func (m *moveSession) native(ctx context.Context, src, dst surge.MoveEndpoint) error {
	in, client := m.Request, m.Worker.Client
	scheduler, _ := m.Operation.SchedulerHandoff["migrationId"].(string)
	if m.Park == nil || m.phase != "" && scheduler == "" {
		return errors.New("native return dependencies missing")
	}
	next := ""
	var snapshot *platformstate.ScheduleTransfer
	var err error
	switch m.phase {
	case "":
		next = keysStep
	case keysStep:
		err = m.transfer(ctx, "keys")
		next = drainStep
	case drainStep:
		err = client.Drain(ctx, src, true)
		next = stopStep
	case stopStep:
		if err := client.NativeDrain(ctx, src, scheduler); err != nil {
			return err
		}
		proof, e := client.NativeStage(ctx, src, dst, scheduler, m.check)
		if e != nil {
			return e
		}
		snapshot = &platformstate.ScheduleTransfer{MigrationID: in.MigrationID, UID: in.UID, Slug: in.Slug, SourceGatewayID: in.From, TargetGatewayID: in.To, SnapshotAt: m.Worker.Now().UnixMilli(), Records: []any{}, Skipped: []any{}, NativeExport: proof}
		next = flushStep
	case flushStep:
		if err := client.NativeFlush(ctx, src, m.check); err != nil {
			return err
		}
		err = m.Preflight(ctx, in, m.check)
		next = finalStep
	case finalStep:
		if m.Operation.CutoverCommittedAt == nil {
			if err := m.transfer(ctx, "final"); err != nil {
				return err
			}
			if err := m.check(ctx); err != nil {
				return err
			}
			return commitSharedCutover(ctx, m.Worker.DB, in, m.Worker.Now().UnixMilli(), m.Operation.Revision)
		}
		next = retireNativeStep
	case retireNativeStep:
		if m.Operation.CutoverCommittedAt == nil {
			return errors.New("writer retirement before cutover")
		}
		if _, err = client.CallSchedulerMigration(ctx, surge.SchedulerMigrationReq{GatewayID: in.From, Slug: in.Slug, Pod: src.Pod, OperationID: scheduler, Phase: "retire"}); err != nil {
			return err
		}
		if err := m.check(ctx); err != nil {
			return err
		}
		err = client.Unmount(ctx, src.Pod, in.From, in.MigrationID, in.Slug)
		next = parkNativeStep
	case parkNativeStep:
		err = m.Park(ctx, m.MoveState, m.check)
		next = restoreStep
	case restoreStep:
		if m.MoveState.Source.DesiredStatus != "paused" || m.Operation.CutoverCommittedAt == nil {
			return errors.New("native writer not parked")
		}
		err = client.ActivateScheduler(ctx, dst.Pod, in.To, in.Slug, scheduler)
		next = cleanupStep
	case cleanupStep:
		if m.Transfer == nil || m.Transfer.RestoredTo != in.To {
			return errors.New("portable scheduler not activated")
		}
		err = client.VerifyTarget(ctx, surge.SurgeUserTransferReq{GatewayID: in.To, MigrationID: in.MigrationID, Slug: in.Slug, TargetPod: dst.Pod, SourcePod: src.Pod})
	default:
		return errors.New("unrecognized native return checkpoint")
	}
	if err != nil {
		return err
	}
	return m.advance(ctx, next, snapshot)
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

const placementBackupActor = "glm-controller-placement-policy"

type backupReleaser interface {
	EraseOwnedSnapshot(context.Context, string, map[string]any, func() error) (bool, error)
}

func committedActivation(op *platformstate.OperationRecord, uid, source, target string) (int64, error) {
	i, h, v := op.Input, op.SchedulerHandoff, op.UserMigrationV2
	if source == "" || op.Kind != "migrate-user" || op.Status != "succeeded" || value(op.Origin) != "automatic" || value(op.CreatedBy) != placementBackupActor || value(op.InputUID) != uid || i["uid"] != uid || i["source"] != "builder-activation-lease" || i["fromGatewayId"] != source || i["toGatewayId"] != target || op.Output["scheduleRestoreFailures"] != nil || op.Output["unreleasedSchedulerFences"] != nil {
		return 0, errComputerChanged
	}
	if v != nil {
		if v["phase"] == "complete" && v["uid"] == uid && v["operationId"] == op.ID && v["sourceGatewayId"] == source && v["targetGatewayId"] == target && number(v["cutoverAt"]) > 0 && number(v["schedulerStagedAt"]) > 0 && number(v["sourceRetiredAt"]) > 0 {
			return number(v["cutoverAt"]), nil
		}
	} else if h["scheduleTransfer"] == true && h["stageAfterCutover"] == true && h["uid"] == uid && h["fromGatewayId"] == source && h["toGatewayId"] == target && op.CutoverCommittedAt != nil && *op.CutoverCommittedAt > 0 {
		return *op.CutoverCommittedAt, nil
	}
	return 0, errors.New("backup retained until scheduler cutover is confirmed")
}

func (d *deploymentReconciler) releaseBackup(ctx context.Context, op platformstate.OperationRecord) operationResult {
	uid, id := value(op.InputUID), value(op.GatewayID)
	archiveID, activation, snapshotID := textField(op.Input, "archiveOperationId"), textField(op.Input, "activationOperationId"), textField(op.Input, "snapshotId")
	if uid == "" || id == "" || archiveID == "" || activation == "" || snapshotID == "" || op.ID != "release-home-backup-"+archiveID || op.Input["ownerUid"] != uid || op.Input["uid"] != uid || op.Input["gatewayId"] != id || value(op.Origin) != "automatic" || value(op.CreatedBy) != placementBackupActor {
		return failed("invalid backup release identity")
	}
	var proven map[string]any
	var gone bool
	guard := func(prove, clear bool) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "builder-home.backup-proof", ReadOnly: !prove && !clear}, func(tx *platformstate.Store) error {
			current, e := tx.Journal.GetOperation(ctx, op.ID)
			if e != nil {
				return e
			}
			if current == nil || current.Status != "running" || current.Revision != op.Revision || current.CancellationRequestedAt != nil {
				return errComputerChanged
			}
			u, e := tx.Users.Get(ctx, uid)
			if e != nil {
				return e
			}
			if u == nil || u.Home.HomeArchive["operationId"] != archiveID || u.AccountLifecycle != nil && u.AccountLifecycle.Status == "erasing" {
				if !prove {
					return errComputerChanged
				}
				gone = true
				return nil
			}
			h := u.Home.HomeArchive
			disk := nestedMap(h, "restoredDisk")
			gen := int(number(h["generation"]))
			if h["phase"] != "restored" || h["targetGatewayId"] != id || nestedMap(h, "snapshot")["id"] != snapshotID || gen < 1 || activation != fmt.Sprintf("builder-activate-%s-g%d", id, gen) || textField(disk, "id") == "" || textField(disk, "source") == "" || disk["id"] != u.Home.HomeDisk["id"] || disk["source"] != u.Home.HomeDisk["source"] {
				return errComputerChanged
			}
			if r := u.Fences.PendingNativeSchedulerRetirement; r != nil && (r["homeDiskId"] != disk["id"] || r["homeDiskSource"] != disk["source"]) {
				if !prove {
					return errComputerChanged
				}
				return nil
			}
			if !prove {
				if !reflect.DeepEqual(h, proven) || h["releaseProvenForActivation"] != activation {
					return errComputerChanged
				}
				if clear {
					deps := &adminapi.ServerDeps{ReleaseEnvironment: d.releaseEnvironment, TestHomeArchiveGrant: d.env["GATEWAY_TEST_HOME_ARCHIVE_GRANT"], Now: d.now}
					if queued, e := adminapi.MaybeArchiveReturnedHome(ctx, tx, deps, u, u.ActivationLease, op.ID); queued || e != nil {
						return e
					}
					return tx.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeArchive": platformstate.Clear}}, &platformstate.UserFence{Revision: u.Revision})
				}
				return nil
			}
			if h["releaseProvenForActivation"] == activation {
				proven = h
				return nil
			}
			receipt, e := tx.Users.GetPlacementReceipt(ctx, uid, textField(h, "leaseId"), gen, "activated")
			if e != nil {
				return e
			}
			move, e := tx.Journal.GetOperation(ctx, activation)
			if e != nil {
				return e
			}
			if receipt == nil || move == nil || move.Status == "pending" || move.Status == "running" {
				return nil
			}
			if receipt["gatewayId"] != id || receipt["operationId"] != activation {
				return errComputerChanged
			}
			at, e := committedActivation(move, uid, textField(receipt, "sharedGatewayId"), id)
			if e != nil {
				return e
			}
			rt, e := tx.FleetRegistry.Get(ctx, id)
			if e != nil {
				return e
			}
			if rt == nil || rt.VMBootRecovery["ready"] != true || textField(h, "restoredInstanceId") == "" || rt.VMBootRecovery["instanceId"] != h["restoredInstanceId"] || number(rt.VMBootRecovery["observedAt"]) < at {
				return nil
			}
			proven = maps.Clone(h)
			proven["releaseProvenForActivation"] = activation
			return tx.Users.Patch(ctx, uid, map[string]any{"home": map[string]any{"homeArchive": proven}}, &platformstate.UserFence{Revision: u.Revision})
		})
	}
	if e := guard(true, false); e != nil {
		return failed(e.Error())
	}
	if gone {
		return operationResult{done: true}
	}
	if proven == nil {
		return operationResult{}
	}
	provider, ok := d.vm.(backupReleaser)
	if !ok {
		return failed("snapshot release provider unavailable")
	}
	check := func() error { return guard(false, false) }
	if e := check(); e != nil {
		return failed(e.Error())
	}
	done, e := provider.EraseOwnedSnapshot(ctx, uid, nestedMap(proven, "snapshot"), check)
	if e != nil {
		var ce *compute.ComputeError
		if errors.As(e, &ce) && (ce.StatusCode == 403 || ce.StatusCode == 408 || ce.StatusCode == 429 || ce.StatusCode >= 500) {
			return operationResult{}
		}
		return failed(e.Error())
	}
	if !done {
		return operationResult{}
	}
	if e = guard(false, true); e != nil {
		return failed(e.Error())
	}
	return operationResult{done: true, output: map[string]any{"homeBackupReleased": true}}
}

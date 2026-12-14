package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type nativeHold struct {
	rootRevision, guestRevision, ownerRevision, opRevision string
	status, owner, zone, instance, name                    string
	rollback                                               bool
}

func readNativeHold(ctx context.Context, tx *platformstate.Store, id, returnID string) (nativeHold, error) {
	var hold nativeHold
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil || rt == nil || value(rt.Runtime) != "gce-vm" || returnID == "" || rt.VMHome["returnOperationId"] != returnID {
		return hold, err
	}
	op, err := tx.Journal.GetOperation(ctx, returnID)
	if err != nil {
		return hold, err
	}
	status := "missing"
	if op != nil {
		status = op.Status
		if !slices.Contains([]string{"failed", "succeeded", "rolled-back"}, status) {
			return hold, nil
		}
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return hold, err
	}
	if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) == "" || value(root.BuilderSlug) == "" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return hold, errors.New("unverified return owner")
	}
	uid := *root.OwnerUID
	if op != nil && (op.Kind != "migrate-user" || op.Input["fromGatewayId"] != id || op.Input["uid"] != uid) {
		return hold, errors.New("return identity changed")
	}
	owner, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return hold, err
	}
	hold = nativeHold{status: status, owner: uid, rootRevision: root.Revision, guestRevision: rt.Revision, name: textField(rt.VM, "instanceName"), instance: textField(rt.VM, "instanceId"), zone: textField(rt.VM, "zone")}
	if owner != nil {
		hold.ownerRevision = owner.Revision
	}
	if op != nil {
		hold.opRevision = op.Revision
		hold.rollback = status != "succeeded" && op.CutoverCommittedAt == nil && root.DesiredStatus == "running" && owner != nil && owner.Gateway != nil && owner.Gateway.GatewayID == id
	}
	if !hold.rollback && ((root.DesiredStatus != "paused" && root.DesiredStatus != "retired") || hold.name == "" || hold.zone == "" || !guestID.MatchString(hold.instance)) {
		return nativeHold{}, errors.New("return source not parked")
	}
	return hold, nil
}
func (d *deploymentReconciler) releaseNativeHold(ctx context.Context, rt platformstate.FleetRegistryRecord) error {
	id, returnID := rt.GatewayID, textField(rt.VMHome, "returnOperationId")
	if returnID == "" {
		return nil
	}
	h, err := readNativeHold(ctx, d.store, id, returnID)
	if err != nil || h.status == "" || h.guestRevision != rt.Revision {
		return err
	}
	if !h.rollback {
		if d.vm == nil {
			return errors.New("return guest observation unavailable")
		}
		vm, err := d.vm.Get(ctx, h.zone, h.name)
		if err != nil {
			return err
		}
		if vm != nil && (vm.Name != h.name || vm.Zone != h.zone || vm.ID != h.instance || !slices.Contains([]string{"SUSPENDED", "TERMINATED", "STOPPED"}, vm.Status)) {
			return errors.New("return guest is running or has changed")
		}
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "native-return-hold-reaper.release"}, func(tx *platformstate.Store) error {
		current, err := readNativeHold(ctx, tx, id, returnID)
		if err != nil || current != h {
			return err
		}
		journalID := "native-return-hold-release-" + id + "-" + returnID
		prior, err := tx.Journal.GetOperation(ctx, journalID)
		if err != nil {
			return err
		}
		if prior != nil && (prior.Status != "succeeded" || prior.Input["gatewayId"] != id || prior.Input["returnOperationId"] != returnID || prior.Output["released"] != true) {
			return errors.New("return receipt conflict")
		}
		home := maps.Clone(rt.VMHome)
		for _, key := range []string{"returnOperationId", "checkpointRequestedAt", "parkRequestedAt"} {
			delete(home, key)
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmHome": home}, &platformstate.FleetRegistryFence{Revision: h.guestRevision}); err != nil {
			return err
		}
		if prior != nil {
			return nil
		}
		now := d.now()
		at := now.UnixMilli()
		return tx.Journal.CreateOperation(ctx, map[string]any{"id": journalID, "kind": "migrate-user", "status": "succeeded", "origin": "automatic", "createdBy": "glm-controller-native-return-hold-reaper", "createdAt": at, "startedAt": at, "completedAt": at, "lastProgressAt": at, "expireAt": now.Add(30 * 24 * time.Hour).UnixMilli(), "gatewayId": id, "input": map[string]any{"gatewayId": id, "returnOperationId": returnID, "returnOperationStatus": h.status}, "output": map[string]any{"released": true}, "steps": []any{}})
	})
}
func (d *deploymentReconciler) releaseNativeHolds(ctx context.Context) error {
	rows, err := d.store.FleetRegistry.ListNativeReturnHolds(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, rt := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := d.releaseNativeHold(ctx, rt); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", rt.GatewayID, err))
		}
	}
	return errors.Join(errs...)
}

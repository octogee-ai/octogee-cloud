package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type retiredHomeEraser interface {
	diskVerifier
	EraseDetachedOwnerHome(context.Context, map[string]any, string, func() error) error
}
type erasureCustody struct {
	parked, home, proof map[string]any
}

func (d *deploymentReconciler) readErasureCustody(ctx context.Context, op platformstate.OperationRecord, uid, id string) (erasureCustody, error) {
	var custody erasureCustody
	invalid := errors.New("retired computer erasure authority unavailable")
	deletionID := textField(op.Input, "deletionId")
	if id == "" || uid == "" || deletionID == "" || op.ID == "" || op.Status != "running" || op.Kind != "erase-user" || op.Input["uid"] != uid {
		return custody, invalid
	}
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.retired-vm-erasure", ReadOnly: true}, func(tx *platformstate.Store) error {
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != op.Revision || current.Kind != op.Kind || current.Input["deletionId"] != deletionID || current.Input["uid"] != uid || current.Status != "running" || current.CancellationRequestedAt != nil {
			return invalid
		}
		job, err := tx.Jobs.GetDeletion(ctx, deletionID)
		if err != nil {
			return err
		}
		now := d.now().UnixMilli()
		if job == nil || job.Version != 1 || job.Status != "hibernating" || job.EraseAfter <= 0 || job.EraseAfter > now || value(job.UID) != uid || value(job.ErasureOperationID) != op.ID {
			return invalid
		}
		proof := job.RetiredGatewayProofs[id]
		if proof["gatewayId"] != id || proof["runtime"] != "gce-vm" || number(proof["completedAt"]) <= 0 || number(proof["completedAt"]) > now || number(proof["version"]) < 1 || textField(proof, "operationId") == "" {
			return invalid
		}
		retired, err := tx.Journal.GetOperation(ctx, textField(proof, "operationId"))
		if err != nil {
			return err
		}
		if retired == nil || retired.Kind != "retire-gateway" || retired.Status != "succeeded" || retired.CompletedAt == nil || *retired.CompletedAt != number(proof["completedAt"]) || retired.Input["gatewayId"] != id || number(retired.Input["retirementClaimVersion"]) != number(proof["version"]) {
			return invalid
		}
		root, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		if root != nil && (!matchesRetirement(root, *retired) || root.GatewayClass != "isolated" || value(root.OwnerUID) != uid) {
			return invalid
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		if rt != nil {
			return invalid
		}
		owner, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if owner == nil || owner.Gateway != nil || owner.AccountLifecycle == nil || owner.AccountLifecycle.DeletionID != deletionID || owner.AccountLifecycle.Status != "erasing" && owner.AccountLifecycle.Status != "deletion_scheduled" {
			return invalid
		}
		f := owner.Fences
		if f.ComputerRecovery != nil || f.RestoreFence != nil || f.RuntimeReset != nil || f.SourceTransferFence != nil || f.PendingNativeSchedulerRetirement != nil || f.Migration != nil || owner.Home.HomeMigration != nil || len(owner.Home.HomeErasure) > 0 {
			return invalid
		}
		assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
		if err != nil {
			return err
		}
		if len(assignments) != 0 {
			return invalid
		}
		if err := adminapi.RetirementUnoccupied(ctx, tx, id, op.ID); err != nil {
			return err
		}
		c, home := owner.Home.Computer, owner.Home.HomeDisk
		if c["gatewayId"] != id || textField(c, "zone") == "" || textField(c, "instanceName") == "" || !guestID.MatchString(textField(c, "instanceId")) || number(c["parkedAt"]) <= 0 || number(c["parkedAt"]) > *retired.CompletedAt || textField(home, "source") == "" || textField(home, "id") == "" || home["zone"] != c["zone"] {
			return invalid
		}
		if actor := textField(retired.Output, "ownerUid"); actor != "" && actor != uid {
			return invalid
		}
		if p := nestedMap(retired.Output, "parked"); p != nil && (p["instanceId"] != c["instanceId"] || p["instanceName"] != c["instanceName"] || p["zone"] != c["zone"]) {
			return invalid
		}
		custody = erasureCustody{parked: c, home: home, proof: proof}
		return nil
	})
	return custody, err
}

func (d *deploymentReconciler) eraseRetiredVM(ctx context.Context, op platformstate.OperationRecord, uid, id string) (bool, error) {
	expected, err := d.readErasureCustody(ctx, op, uid, id)
	if err != nil {
		return false, err
	}
	provider, ok := d.vm.(retiredHomeEraser)
	invalid := errors.New("retired VM identity or disk custody changed")
	if !ok || d.releaseEnvironment == "" {
		return false, invalid
	}
	c := expected.parked
	zone, name := textField(c, "zone"), textField(c, "instanceName")
	check := func() error {
		current, err := d.readErasureCustody(ctx, op, uid, id)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(expected, current) {
			return invalid
		}
		return nil
	}
	observe := func() (*compute.VmDescription, error) {
		owner := strings.ToLower(uid)
		byGateway, err := d.vm.List(ctx, "", map[string]string{"octogee-gateway-id": strings.ToLower(id), "octogee-environment": d.releaseEnvironment})
		if err != nil {
			return nil, err
		}
		byOwner, err := d.vm.List(ctx, "", map[string]string{"octogee-owner-uid": owner, "octogee-environment": d.releaseEnvironment})
		if err != nil {
			return nil, err
		}
		vm, err := d.vm.Get(ctx, zone, name)
		if err != nil {
			return nil, err
		}
		if vm == nil && len(byGateway) == 0 && len(byOwner) == 0 {
			return nil, nil
		}
		if vm == nil || len(byGateway) != 1 || len(byOwner) != 1 {
			return nil, invalid
		}
		for _, v := range []compute.VmDescription{*vm, byOwner[0], byGateway[0]} {
			if v.Status != "SUSPENDED" && v.Status != "TERMINATED" && v.Status != "STOPPED" || v.Name != name || v.Zone != zone || v.ID != c["instanceId"] || v.Metadata["gateway-id"] != id || v.Metadata["octogee-owner-uid"] != uid || v.Labels["octogee-owner-uid"] != owner || v.Labels["octogee-environment"] != d.releaseEnvironment || v.Labels["octogee-gateway-id"] != strings.ToLower(id) || v.Labels["purpose"] != "octogee-computer" {
				return nil, invalid
			}
		}
		if len(vm.Disks) != 2 {
			return nil, invalid
		}
		for _, disk := range vm.Disks {
			if disk.Boot != disk.AutoDelete {
				return nil, invalid
			}
		}
		disks, err := provider.VerifiedGuestDisks(ctx, *vm, uid, id)
		if err != nil {
			return nil, err
		}
		if disks.Home["id"] != expected.home["id"] || disks.Home["source"] != expected.home["source"] {
			return nil, invalid
		}
		return vm, nil
	}
	vm, err := observe()
	if err != nil {
		return false, err
	}
	if vm != nil {
		if err := check(); err != nil {
			return false, err
		}
		if err := d.vm.Delete(ctx, zone, name); err != nil {
			return false, err
		}
	}
	absent := func() error {
		vm, err := observe()
		if err != nil {
			return err
		}
		if vm != nil {
			return invalid
		}
		return check()
	}
	if err := absent(); err != nil {
		return false, err
	}
	if err := provider.EraseDetachedOwnerHome(ctx, expected.home, uid, absent); err != nil {
		return false, err
	}
	return true, nil
}

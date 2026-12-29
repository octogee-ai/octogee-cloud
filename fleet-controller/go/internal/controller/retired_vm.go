package controller

import (
	"context"
	"errors"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

const replacedVM = "replaced-gce-vm"

type retiredHomeEraser interface {
	diskVerifier
	EraseDetachedOwnerHome(context.Context, map[string]any, string, func() error) error
}
type erasureCustody struct {
	parked, home, proof, archive map[string]any
}

func (d *deploymentReconciler) readErasureCustody(ctx context.Context, op platformstate.OperationRecord, uid, id string) (erasureCustody, error) {
	var custody erasureCustody
	invalid := errors.New("retired computer erasure authority unavailable")
	deletionID := textField(op.Input, "deletionId")
	if id == "" || uid == "" || deletionID == "" || op.ID == "" || op.Status != "running" || op.Kind != "erase-user" || op.Input["uid"] != uid {
		return custody, invalid
	}
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.retired-vm-erasure", ReadOnly: true}, func(tx *platformstate.Store) error {
		now := d.now().UnixMilli()
		claim, err := readDeletionClaim(ctx, tx, op, now)
		if err != nil {
			return err
		}
		job, owner := claim.job, claim.owner
		if job.EraseAfter <= 0 || unsafeErasureMigration(owner.Home.HomeMigration) || len(owner.Home.HomeErasure) > 0 {
			return invalid
		}
		proof := job.RetiredGatewayProofs[id]
		if proof["gatewayId"] != id || proof["runtime"] != "gce-vm" && proof["runtime"] != replacedVM || number(proof["completedAt"]) <= 0 || number(proof["completedAt"]) > now || number(proof["version"]) < 1 || textField(proof, "operationId") == "" {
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
		if err := adminapi.RetirementUnoccupied(ctx, tx, id, op.ID); err != nil {
			return err
		}
		c, home := owner.Home.Computer, owner.Home.HomeDisk
		if proof["runtime"] == replacedVM {
			replaced := nestedMap(retired.Output, "replacedComputer")
			disk := nestedMap(replaced, "home")
			if retired.Output["ownerUid"] != uid || !retiredComputer(replaced, disk, id, *retired.CompletedAt) || !otherHome(disk, home) || c["instanceId"] == replaced["instanceId"] || c["gatewayId"] == id {
				return invalid
			}
			custody = erasureCustody{parked: replaced, home: disk, proof: proof}
			return nil
		}
		archive := owner.Home.HomeArchive
		if archive != nil {
			if owner.AccountLifecycle.Status != "erasing" || value(job.ArchiveID) == "" || owner.AccountLifecycle.EraseAfter == nil || *owner.AccountLifecycle.EraseAfter != job.EraseAfter || owner.Home.HomeStorage != nil {
				return invalid
			}
			if e := adminapi.ArchivedHomeProof(ctx, tx, owner); e != nil {
				return e
			}
			switch archive["phase"] {
			case "archived":
				if archive["gatewayId"] != id || c != nil || retired.Output["parked"] != nil || retired.Output["ownerUid"] != uid {
					return invalid
				}
				custody = erasureCustody{archive: archive, home: home, proof: proof}
				return nil
			case "restored":
				if archive["targetGatewayId"] != id || c["instanceId"] != archive["restoredInstanceId"] {
					return invalid
				}
			default:
				return invalid
			}
		}
		if !retiredComputer(c, home, id, *retired.CompletedAt) {
			return invalid
		}
		if actor := textField(retired.Output, "ownerUid"); actor != "" && actor != uid {
			return invalid
		}
		if p := nestedMap(retired.Output, "parked"); p != nil && (p["instanceId"] != c["instanceId"] || p["instanceName"] != c["instanceName"] || p["zone"] != c["zone"]) {
			return invalid
		}
		custody = erasureCustody{parked: c, home: home, proof: proof, archive: archive}
		return nil
	})
	return custody, err
}

func retiredComputer(c, home map[string]any, id string, completedAt int64) bool {
	return c["gatewayId"] == id && textField(c, "zone") != "" && textField(c, "instanceName") != "" && guestID.MatchString(textField(c, "instanceId")) &&
		number(c["parkedAt"]) > 0 && number(c["parkedAt"]) <= completedAt && textField(home, "source") != "" && textField(home, "id") != "" && home["zone"] == c["zone"]
}

func (d *deploymentReconciler) computerPurpose(vm compute.VmDescription, uid, id string) bool {
	switch vm.Labels["purpose"] {
	case "octogee-computer":
		return true
	case "octogee-rebuild-candidate":
		return vm.Name == rebuiltComputerName(d.releaseEnvironment, uid, id)
	}
	return false
}

func (d *deploymentReconciler) computerLabels(vm compute.VmDescription, id string) bool {
	return d.releaseEnvironment != "" && vm.Labels["octogee-environment"] == d.releaseEnvironment && vm.Labels["octogee-gateway-id"] == strings.ToLower(id)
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
	if expected.archive["phase"] == "archived" {
		return d.eraseArchivedSnapshot(ctx, expected, uid, check)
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
		if expected.proof["runtime"] == replacedVM {
			byOwner = slices.DeleteFunc(byOwner, func(v compute.VmDescription) bool { return v.ID != c["instanceId"] })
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
			if v.Status != "SUSPENDED" && v.Status != "TERMINATED" && v.Status != "STOPPED" || v.Name != name || v.Zone != zone || v.ID != c["instanceId"] || v.Metadata["gateway-id"] != id || v.Metadata["octogee-owner-uid"] != uid || v.Labels["octogee-owner-uid"] != owner || !d.computerLabels(v, id) || !d.computerPurpose(v, uid, id) {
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
	if expected.archive != nil {
		return d.eraseArchivedSnapshot(ctx, expected, uid, absent)
	}
	return true, nil
}

// homeWithoutComputer returns the home disk of an owner whose computer is gone,
// as when a new gateway never got one. It is nil when the owner has neither.
// Nothing else may still use the disk; replaced computers have their own disks.
func (d *deploymentReconciler) homeWithoutComputer(ctx context.Context, owner *platformstate.PlatformUserRecord, proofs map[string]map[string]any) (map[string]any, error) {
	h := owner.Home
	if h.Computer != nil || h.HomeArchive != nil {
		return nil, deletionChanged("computer")
	}
	if h.HomeDisk == nil {
		return nil, nil
	}
	if textField(h.HomeDisk, "id") == "" || textField(h.HomeDisk, "source") == "" || unsafeErasureMigration(h.HomeMigration) || len(h.HomeErasure) > 0 {
		return nil, deletionChanged("home disk")
	}
	if d.vm == nil || d.releaseEnvironment == "" {
		return nil, deletionChanged("computer provider")
	}
	found, err := d.vm.List(ctx, "", map[string]string{"octogee-owner-uid": strings.ToLower(owner.UID), "octogee-environment": d.releaseEnvironment})
	if err != nil {
		return nil, err
	}
	for _, vm := range found {
		if proofs[vm.Metadata["gateway-id"]]["runtime"] != replacedVM {
			return nil, deletionChanged("unknown computer")
		}
	}
	return h.HomeDisk, nil
}

func (d *deploymentReconciler) eraseHomeWithoutComputer(ctx context.Context, op platformstate.OperationRecord) error {
	read := func() (map[string]any, error) {
		claim, err := readDeletionClaim(ctx, d.store, op, d.now().UnixMilli())
		if err != nil || claim.owner.Home.Computer != nil || claim.owner.Home.HomeArchive != nil {
			return nil, err
		}
		return d.homeWithoutComputer(ctx, claim.owner, nil)
	}
	home, err := read()
	if err != nil || home == nil {
		return err
	}
	provider, ok := d.vm.(retiredHomeEraser)
	if !ok {
		return deletionChanged("computer provider")
	}
	return provider.EraseDetachedOwnerHome(ctx, home, textField(op.Input, "uid"), func() error {
		current, err := read()
		if err == nil && !reflect.DeepEqual(home, current) {
			err = deletionChanged("home disk")
		}
		return err
	})
}

func unsafeErasureMigration(m map[string]any) bool {
	return m != nil && (m["phase"] != "complete" || m["id"] != nil || m["source"] != nil || m["target"] != nil || m["copy"] != nil)
}

// The archive operation proves the original source disposition. Check the
// current provider state independently before releasing the final backup.
func (d *deploymentReconciler) eraseArchivedSnapshot(ctx context.Context, expected erasureCustody, uid string, check func() error) (bool, error) {
	provider, ok := d.vm.(interface {
		backupReleaser
		ArchiveDisksAbsent(context.Context, string, []string) (bool, error)
	})
	if !ok {
		return false, errDeletionChanged
	}
	a := expected.archive
	snapshot, boot := nestedMap(a, "snapshot"), nestedMap(a, "bootDisk")
	disk := textField(snapshot, "sourceDisk")
	zone := path.Base(path.Dir(path.Dir(disk)))
	original, system := path.Base(disk), path.Base(textField(boot, "source"))
	project := d.env["GATEWAY_COMPUTE_PROJECT_ID"]
	base := "projects/" + project + "/zones/" + zone + "/disks/"
	if project == "" || snapshot["projectId"] != project || disk != base+original || boot["source"] != base+system || original == system || !guestID.MatchString(textField(boot, "id")) {
		return false, errDeletionChanged
	}
	verify := func() error {
		if e := check(); e != nil {
			return e
		}
		machines, e := d.vm.List(ctx, "", map[string]string{"octogee-environment": d.releaseEnvironment, "octogee-owner-uid": strings.ToLower(uid)})
		if e != nil {
			return e
		}
		if len(machines) != 0 {
			return errDeletionChanged
		}
		absent, e := provider.ArchiveDisksAbsent(ctx, zone, []string{original, system})
		if e != nil {
			return e
		}
		if !absent {
			return errDeletionChanged
		}
		return check()
	}
	if e := verify(); e != nil {
		return false, e
	}
	return provider.EraseOwnedSnapshot(ctx, uid, snapshot, verify)
}

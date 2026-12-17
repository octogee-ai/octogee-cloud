package controller

import (
	"context"
	"errors"
	"reflect"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

// Include the boot disk in the return proof even when there was no previous
// prewarm, and keep the same pin across failed installations and retries.
func (d *deploymentReconciler) verifyStoppedDisks(ctx context.Context, owner *platformstate.PlatformUserRecord, proof compute.GuestDisks) error {
	id := textField(owner.Fences.PendingNativeSchedulerRetirement, "returnOperationId")
	op, err := d.store.Journal.GetOperation(ctx, id)
	if err != nil {
		return err
	}
	if op != nil && value(op.InputUID) == owner.UID && op.Status == "succeeded" {
		park := nestedMap(op.Output, "nativeSourcePark")
		if park["parked"] == "stopped" && park["bootDiskId"] == proof.BootDiskID && park["bootImageId"] == proof.BootImageID &&
			park["homeDiskId"] == proof.Home["id"] && park["homeDiskSource"] == proof.Home["source"] {
			return nil
		}
	}
	return errors.New("stopped return disks changed")
}

func (d *deploymentReconciler) wakeRetained(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, vm *compute.VmDescription, owner *platformstate.PlatformUserRecord) error {
	id, uid := root.GatewayID, value(root.OwnerUID)
	refuse := errors.New("retained guest custody changed before resumption")
	verifier, ok := d.vm.(diskVerifier)
	stopped := rt.VM["status"] == "TERMINATED" && rt.VM["stopReason"] == "idle"
	if !ok || !d.promotedInstance(rt, vm) || !adminapi.CurrentBuilderHome(&root, rt, owner) || !adminapi.ParkedCandidate(&root, owner, uid) || checkVMStorage(root, owner) != nil || owner.Home.HomeDisk == nil || !stopped && rt.VM["status"] != "SUSPENDED" || rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != value(owner.Slug) || rt.VMStopOnPark != nil || vm.Status != rt.VM["status"] && vm.Status != "RUNNING" {
		return refuse
	}
	f := owner.Fences
	prepared := nestedMap(owner.Home.HomeMigration, "preparedFor")
	if !owner.Admitted || f.Migration != nil || f.RestoreFence != nil || f.RuntimeResetPending() || f.ComputerRecovery != nil || len(owner.Home.HomeErasure) > 0 || owner.Home.HomeMigration["phase"] != "complete" || prepared["leaseId"] != root.Allocation.LeaseID || number(prepared["generation"]) != int64(root.Allocation.Generation) || prepared["sizingKey"] != value(root.SizingProfile) {
		return refuse
	}
	if err := firstSource(ctx, d.store, root, owner); err != nil {
		return err
	}
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	if rel == nil {
		return refuse
	}
	desired, _ := adminapi.GuestImageRefs(rel.Payload)
	if desired == "" || surge.ImmutableImage(vm.Metadata["gateway-image"]) != desired {
		return refuse
	}
	proof, err := verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
	if err != nil {
		return err
	}
	if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) || !guestID.MatchString(textField(proof.Home, "id")) || proof.Home["id"] != owner.Home.HomeDisk["id"] || proof.Home["source"] != owner.Home.HomeDisk["source"] {
		return refuse
	}
	if stopped {
		if err := d.verifyStoppedDisks(ctx, owner, proof); err != nil {
			return err
		}
	}
	history, err := d.store.Journal.ListOperationsForUID(ctx, uid, "prewarm-gateway", []string{"succeeded"})
	if err != nil {
		return err
	}
	var latest *platformstate.OperationRecord
	for i := range history {
		op := &history[i]
		if value(op.GatewayID) == id && op.Output["prewarmState"] == "parked" && number(op.Output["release"]) == int64(root.DesiredRelease) && (latest == nil || op.CreatedAt > latest.CreatedAt) {
			latest = op
		}
	}
	if latest != nil && (latest.Output["instanceId"] != vm.ID || latest.Output["bootDiskId"] != proof.BootDiskID || latest.Output["bootImageId"] != proof.BootImageID || latest.Output["homeDiskId"] != proof.Home["id"]) {
		return refuse
	}
	previous, revision, err := d.store.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return err
	}
	identity := nestedMap(previous, "builderIdentity")
	if previous["gatewayId"] != id || previous["homeRestoreCheckpoint"] != nil || identity["ownerUid"] != uid || identity["builderSlug"] != value(root.BuilderSlug) || revision == "" || number(identity["generation"]) > int64(root.Allocation.Generation) {
		return refuse
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	opts, _, err := d.vmReleaseOptions(ctx, root, rt, rel)
	if err != nil {
		return err
	}
	bundle, err := d.renderVMRelease(ctx, root, rt, owner, opts, bridge, previous)
	if err != nil {
		return err
	}
	if err := verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
		return err
	}
	// Resume may finish before the controller records its observation. In
	// that case require the already staged bundle for this exact allocation.
	if vm.Status == "RUNNING" {
		bundle["renderedAt"] = previous["renderedAt"]
		if helm.CanonicalFingerprint(previous) != helm.CanonicalFingerprint(bundle) {
			return refuse
		}
	}
	guard := func(ctx context.Context, stage bool, observed *compute.VmDescription) error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.wake-retained", ReadOnly: !stage && observed == nil}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			live, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			user, err := tx.Users.Get(ctx, uid)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || user == nil || user.Revision != owner.Revision || live == nil {
				return refuse
			}
			if live.Revision != rt.Revision && (observed == nil || !sameWakeCustody(*rt, *live, root.Allocation.Generation)) {
				return refuse
			}
			if stopped || vmhealth.BootRecoveryBlocked(live) {
				ok, err := adminapi.FrozenReturn(ctx, tx, current, live, user, d.now().UnixMilli())
				if err != nil {
					return err
				}
				if !ok {
					return refuse
				}
			}
			if err := firstSource(ctx, tx, root, user); err != nil {
				return err
			}
			occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
			if err != nil {
				return err
			}
			ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
			if err != nil {
				return err
			}
			if len(ops) > 0 || len(occupants) > 0 {
				return refuse
			}
			stored, rev, err := tx.Gateways.GetVMRuntime(ctx, id)
			if err != nil {
				return err
			}
			if stage {
				if rev != revision {
					return refuse
				}
				return tx.Gateways.PutVMRuntime(ctx, id, bundle)
			}
			if helm.CanonicalFingerprint(stored) != helm.CanonicalFingerprint(bundle) {
				return refuse
			}
			if observed != nil {
				return d.recordObservedVM(ctx, tx, root, live, observed, "start")
			}
			return nil
		})
	}
	if vm.Status == "RUNNING" {
		// Re-read after disk and chart verification. A retry must not turn
		// an interrupted observation into a second provider start.
		latest, err := operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(vm, latest) {
			return refuse
		}
		return guard(ctx, false, latest)
	}
	if err := guard(ctx, true, nil); err != nil {
		return err
	}
	check := func(ctx context.Context) error { return guard(ctx, false, nil) }
	started, err := operateVM(ctx, d.vm, root, *rt, "start", check)
	if err != nil {
		return err
	}
	if surge.ImmutableImage(started.Metadata["gateway-image"]) != desired {
		return refuse
	}
	after, err := verifier.VerifiedGuestDisks(ctx, *started, uid, id)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(after, proof) {
		return refuse
	}
	return guard(ctx, false, started)
}

// A boot heartbeat can win the race with the provider's resume response.
// Only the final power observation may absorb it. All admission checks
// before the provider call still require the exact registry revision.
func sameWakeCustody(before, live platformstate.FleetRegistryRecord, generation int) bool {
	if raw := live.Heartbeat["configuredBuilder"]; raw != nil && !reflect.DeepEqual(raw, before.Heartbeat["configuredBuilder"]) {
		claim := nestedMap(live.Heartbeat, "configuredBuilder")
		if claim["state"] != "claimed" || number(claim["generation"]) != int64(generation) {
			return false
		}
	}
	if nestedMap(live.Heartbeat, "openclawProcess")["migrationId"] != nil {
		return false
	}
	for _, key := range []string{"mountedCustomers", "migratingIn"} {
		if items, ok := live.Heartbeat[key].([]any); live.Heartbeat[key] != nil && (!ok || len(items) != 0) {
			return false
		}
	}
	if number(live.Heartbeat["lastHeartbeatAt"]) <= number(before.Heartbeat["lastHeartbeatAt"]) {
		return false
	}
	before.Revision, before.Heartbeat = live.Revision, live.Heartbeat
	return reflect.DeepEqual(before, live)
}

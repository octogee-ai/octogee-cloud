package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/convergence"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

func (d *deploymentReconciler) unmountUser(ctx context.Context, gatewayID, operationID, slug string) error {
	if gatewayID == "" || slug == "" || operationID == "" {
		return errors.New("unmount requires gateway, operation and user")
	}
	if sleeping, err := d.isGatewaySleeping(ctx, gatewayID); err != nil {
		return err
	} else if sleeping {
		return nil
	}
	if d.surge == nil {
		return errors.New("unmount requires gateway, operation and user")
	}
	root, err := d.store.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return err
	}
	if root == nil || root.DesiredStatus == "retired" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return errors.New("unmount gateway unavailable")
	}
	var pod surge.SurgePod
	switch root.GatewayClass {
	case "isolated":
		if value(root.BuilderSlug) != slug {
			return errors.New("unmount owner changed")
		}
		pod, err = d.isolatedMovePod(ctx, *root, true)
	case "shared":
		pod, err = d.movePod(ctx, gatewayID)
	default:
		return errors.New("unmount runtime unknown")
	}
	if err != nil {
		return err
	}
	return d.surge.Unmount(ctx, pod, gatewayID, operationID, slug)
}

var errRetirementRetried = errors.New("owned gateway retirement failed and starts again")

func (d *deploymentReconciler) retireOwnedGateway(ctx context.Context, op platformstate.OperationRecord, uid, gatewayID string) (bool, error) {
	done, retried := false, false
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.retire-owned"}, func(tx *platformstate.Store) error {
		done, retried = false, false
		current, err := tx.Journal.GetOperation(ctx, op.ID)
		if err != nil {
			return err
		}
		if uid == "" || gatewayID == "" || current == nil || current.Revision != op.Revision || current.Status != "running" || current.CancellationRequestedAt != nil || (current.Kind != "suspend-user" && current.Kind != "erase-user") || current.Input["uid"] != uid {
			return errors.New("gateway owner retirement claim changed")
		}
		root, err := tx.Gateways.GetRoot(ctx, gatewayID)
		if err != nil {
			return err
		}
		if root == nil || root.GatewayClass != "isolated" || value(root.OwnerUID) != uid {
			return errors.New("isolated gateway ownership changed")
		}
		if root.DesiredStatus == "retired" {
			prior, err := tx.Journal.GetOperation(ctx, textField(root.RetirementClaim, "operationId"))
			if err != nil {
				return err
			}
			rt, err := tx.FleetRegistry.Get(ctx, gatewayID)
			if err != nil {
				return err
			}
			if prior == nil && op.Kind == "suspend-user" {
				return pauseClosingGateway(ctx, tx, root, op.ID, d.now().UnixMilli())
			}
			if prior == nil || prior.Kind != "retire-gateway" || prior.Input["gatewayId"] != gatewayID || !matchesRetirement(root, *prior) || !slices.Contains([]string{"succeeded", "pending", "running", "failed"}, prior.Status) {
				return errors.New("owned gateway retirement proof missing")
			}
			if prior.Status == "failed" {
				retried = true
				return tx.Journal.PatchOperation(ctx, prior.ID, convergence.RearmRetirementPatch(), &platformstate.OperationFence{Revision: prior.Revision, Statuses: []string{"failed"}})
			}
			done = prior.Status == "succeeded" && rt == nil
			return nil
		}
		id := "retire-" + op.ID + "-" + gatewayID
		if root.RetirementVersion != nil {
			id += "-" + strconv.Itoa(*root.RetirementVersion)
		}
		return adminapi.ClaimRetirement(ctx, tx, root, id, "account-lifecycle", d.now().UnixMilli(), map[string]any{"source": "account-lifecycle", "parentOperationId": op.ID})
	})
	if err == nil && retried {
		// Reporting the failure gives the next retirement the normal backoff.
		err = errRetirementRetried
	}
	return done, err
}

// closingOwnerPoweredOff reports a computer that cannot run again: its owner is
// closing their account. Its last health sample no longer matters. retirementVM
// asks the provider whether it is really off.
func closingOwnerPoweredOff(owner *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord) bool {
	return closingAccount(owner) && poweredOff(rt.VM["status"])
}

// savedBeforeStart reports a whole home checkpoint of this computer from before
// its last start, and no workload since that start.
func savedBeforeStart(rt *platformstate.FleetRegistryRecord) bool {
	start, beat := number(rt.VM["startedAt"]), number(rt.Heartbeat["lastHeartbeatAt"])
	last := nestedMap(rt.VMHome, "lastCheckpoint")
	saved := number(last["completedAt"])
	return beat > 0 && beat < start && saved > 0 && saved < start && last["instanceId"] == rt.VM["instanceId"] && last["coverage"] == "builder-home-v2"
}

// servingShared returns the owner's only assignment if a shared gateway serves them.
func servingShared(ctx context.Context, tx *platformstate.Store, owner *platformstate.PlatformUserRecord) (*platformstate.GatewayAssignment, error) {
	if owner.Gateway == nil || !strings.HasPrefix(owner.Gateway.GatewayID, "shared-") {
		return nil, nil
	}
	rows, err := tx.Gateways.ListAssignmentsForUID(ctx, owner.UID)
	if err != nil || len(rows) != 1 || rows[0].GatewayID != owner.Gateway.GatewayID || rows[0].State != "serving" || rows[0].Slug != value(owner.Slug) {
		return nil, err
	}
	return &rows[0], nil
}

// A background update that failed to start the computer was rolled back. The
// computer is off again and its owner never left Shared.
func updateRolledBack(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord) (bool, error) {
	mounts, _ := rt.Heartbeat["mountedCustomers"].([]any)
	if owner == nil || len(mounts) != 0 || !onlyParkOwner(rt, value(root.BuilderSlug)) || !savedBeforeStart(rt) {
		return false, nil
	}
	shared, err := servingShared(ctx, tx, owner)
	if err != nil || shared == nil {
		return false, err
	}
	update, err := adminapi.RolledBackBeforeRetirement(ctx, tx, root, rt, owner)
	return update != nil, err
}

// A failed start after a completed return can report an unavailable bundle
// without ever starting the workload. Require evidence from both leases.
func failedStartAfterReturn(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord) (bool, error) {
	a, l, prior := root.Allocation, owner.ActivationLease, owner.Fences.PendingNativeSchedulerRetirement
	if !vmhealth.StoppedBeforeService(rt) || a == nil || prior == nil || l["status"] != "failed" ||
		l["leaseId"] != a.LeaseID || number(l["generation"]) != int64(a.Generation) ||
		l["targetGatewayId"] != root.GatewayID || l["activationOperationId"] != nil || l["pendingDemand"] != nil ||
		l["returnOperationId"] != nil || l["activeAt"] != nil || number(l["failedAt"]) < number(rt.VM["updatedAt"]) {
		return false, nil
	}
	start, requested := number(rt.VM["startedAt"]), number(l["requestedAt"])
	if prior["sourceGatewayId"] != root.GatewayID || prior["instanceId"] != rt.VM["instanceId"] ||
		prior["instanceName"] != rt.VM["instanceName"] || prior["zone"] != rt.VM["zone"] ||
		number(prior["completedAt"]) >= requested || requested > start ||
		!savedBeforeStart(rt) || number(nestedMap(rt.VMHome, "lastCheckpoint")["completedAt"]) < number(prior["completedAt"]) {
		return false, nil
	}
	shared, err := servingShared(ctx, tx, owner)
	if err != nil || shared == nil || l["sourceGatewayId"] != shared.GatewayID || int64(shared.Epoch) != number(l["sourceAssignmentEpoch"]) {
		return false, err
	}
	activated, err := tx.Users.GetPlacementReceipt(ctx, owner.UID, a.LeaseID, a.Generation, "activated")
	if err != nil || activated != nil {
		return false, err
	}
	receipt, err := tx.Users.GetPlacementReceipt(ctx, owner.UID, a.LeaseID, a.Generation, "activation-failed")
	if err != nil || receipt["gatewayId"] != root.GatewayID || number(receipt["at"]) != number(l["failedAt"]) {
		return false, err
	}
	return adminapi.ConfirmedSchedulerRetirement(ctx, tx, *owner)
}

// A stopped computer cannot send another sample. retirementVM separately
// verifies that it is really off and still has its disks.
func recoveredBeforeServing(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, owner *platformstate.PlatformUserRecord, reason string) (bool, error) {
	mounts, _ := rt.Heartbeat["mountedCustomers"].([]any)
	if owner == nil || !poweredOff(rt.VM["status"]) || len(mounts) != 0 || !onlyParkOwner(rt, value(root.BuilderSlug)) {
		return false, nil
	}
	if vmhealth.EarlierBootSampleBlocked(rt) {
		if reason != "provisioning-target-paused" {
			return false, nil
		}
		if ok, err := failedStartAfterReturn(ctx, tx, root, rt, owner); err != nil || !ok {
			return false, err
		}
	}
	recovered, err := adminapi.RecoveredWithoutWorkload(ctx, tx, root)
	if err != nil || !recovered {
		return false, err
	}
	return adminapi.NeverMovedIn(ctx, tx, root, owner)
}

func closingAccount(owner *platformstate.PlatformUserRecord) bool {
	return owner != nil && owner.AccountLifecycle != nil && (owner.AccountLifecycle.Status == "deletion_scheduled" || owner.AccountLifecycle.Status == "erasing")
}

func replacedComputer(rt *platformstate.FleetRegistryRecord) bool {
	return rt != nil && rt.VMHome["durableRebuildRetiredHome"] != nil
}

func closingReplacedHome(owner *platformstate.PlatformUserRecord, rt *platformstate.FleetRegistryRecord) map[string]any {
	if !replacedComputer(rt) || !closingAccount(owner) {
		return nil
	}
	record, current := nestedMap(rt.VMHome, "durableRebuildRetiredHome"), owner.Home.HomeDisk
	home := nestedMap(record, "home")
	if record["uid"] != owner.UID || record["instanceId"] != rt.VM["instanceId"] || !otherHome(home, current) || owner.Home.Computer["instanceId"] == rt.VM["instanceId"] || owner.Home.Computer["gatewayId"] == rt.GatewayID {
		return nil
	}
	return home
}

func otherHome(home, current map[string]any) bool {
	return adminapi.ValidRebuildDisk(home) && textField(current, "id") != "" && textField(current, "source") != "" && home["id"] != current["id"] && home["source"] != current["source"]
}

func matchesRetirement(root *platformstate.GatewayRoot, op platformstate.OperationRecord) bool {
	if root == nil || root.DesiredStatus != "retired" || root.RuntimeRestartFence != nil || root.RetirementVersion == nil || *root.RetirementVersion <= 0 {
		return false
	}
	claim := root.RetirementClaim
	version := int64(*root.RetirementVersion)
	return claim["operationId"] == op.ID && claim["phase"] == "claimed" && number(claim["claimedAt"]) > 0 && number(claim["version"]) == version && number(op.Input["retirementClaimVersion"]) == version
}

type retirement struct {
	root             *platformstate.GatewayRoot
	rt               *platformstate.FleetRegistryRecord
	user             *platformstate.PlatformUserRecord
	removedPod       kube.GatewayPodDiagnostic
	rebuildCandidate bool
	withoutComputer  bool
}

// The broker records preStop start/completion on the root during Helm
// uninstall. These are observations, never a substitute for retirement
// authority. Permit only this change for the pod observed before removal.
func (r *retirement) observedPreStop(root *platformstate.GatewayRoot) bool {
	pod := r.removedPod
	if value(pod.UID) == "" || pod.Name == "" || r.rt == nil || value(r.rt.Runtime) != "cluster" || r.rt.VM != nil || r.rt.VMInstance != nil {
		return false
	}
	event := root.LastPreStopFlush
	if event["reason"] != "prestop" || event["gatewayClass"] != root.GatewayClass ||
		(event["phase"] != "started" && event["phase"] != "completed") ||
		number(event["at"]) < number(root.RetirementClaim["claimedAt"]) ||
		reflect.DeepEqual(event, r.root.LastPreStopFlush) {
		return false
	}
	if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
		if root.EphemeralWriter["podUid"] != value(pod.UID) || root.EphemeralWriter["podName"] != pod.Name ||
			event["podUid"] != value(pod.UID) || event["podName"] != pod.Name {
			return false
		}
	} else if event["podUid"] != nil || event["podName"] != nil {
		return false
	}
	expected := *r.root
	expected.LastPreStopFlush, expected.Revision = event, root.Revision
	return reflect.DeepEqual(expected, *root)
}

func (r *retirement) check(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord) error {
	id := textField(op.Input, "gatewayId")
	invalid := func(scope string) error { return errors.New("retirement authority changed: " + scope) }
	current, err := tx.Journal.GetOperation(ctx, op.ID)
	if err != nil {
		return err
	}
	if current == nil || current.Revision != op.Revision || current.Status != "running" || current.Kind != "retire-gateway" || current.CancellationRequestedAt != nil {
		return invalid("operation")
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return err
	}
	if !matchesRetirement(root, op) || r.root != nil && root.Revision != r.root.Revision && !r.observedPreStop(root) {
		return invalid("gateway root")
	}
	if err := adminapi.RetirementUnoccupied(ctx, tx, id, op.ID); err != nil {
		return err
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if r.root != nil && ((rt == nil) != (r.rt == nil) || rt != nil && (value(rt.Runtime) != value(r.rt.Runtime) || rt.VM["instanceId"] != r.rt.VM["instanceId"] || rt.VM["instanceName"] != r.rt.VM["instanceName"] || rt.VM["zone"] != r.rt.VM["zone"])) {
		return invalid("runtime")
	}
	cand, candUID, isCandidate := preparingRebuildCandidate(root, rt)
	var owner *platformstate.PlatformUserRecord
	if uid := value(root.OwnerUID); uid != "" {
		owner, err = tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if owner == nil || owner.UID != uid || value(owner.Slug) != value(root.BuilderSlug) || owner.Fences.ComputerRecovery != nil || owner.Fences.RestoreFence != nil || owner.Fences.RuntimeResetPending() {
			return invalid("owner")
		}
		if owner.Fences.Migration != nil {
			if !isCandidate {
				return invalid("owner")
			}
			unrelated, err := unrelatedCandidateMigration(ctx, tx, owner, id, rt, cand)
			if err != nil {
				return err
			}
			if !unrelated {
				return invalid("owner")
			}
		}
		if r.user != nil && (value(owner.AgentStoreShardID) != value(r.user.AgentStoreShardID) || !reflect.DeepEqual(owner.Home.HomeDisk, r.user.Home.HomeDisk) || !reflect.DeepEqual(owner.Home.HomeArchive, r.user.Home.HomeArchive)) {
			return invalid("owner home")
		}
	}
	claim := root.RetirementClaim
	expiredCandidate := isCandidate &&
		op.Input["expiredDurableRebuildPreparation"] == true &&
		value(op.CreatedBy) == adminapi.ExpiredRebuildPreparationActor &&
		value(op.Origin) == "automatic" &&
		op.ID == expiredRebuildPreparationOperationID(id)
	if isCandidate {
		if owner == nil || owner.UID != candUID {
			return invalid("rebuild candidate")
		}
		retirable, err := retirableRebuildCandidate(ctx, tx, root, rt, owner, cand, candUID)
		if err != nil {
			return err
		}
		if !retirable {
			return invalid("rebuild candidate")
		}
	}
	closingCluster := adminapi.ClosingIsolatedClusterGateway(root, rt, owner, value(op.CreatedBy), textField(op.Input, "source"))
	if !expiredCandidate && !closingCluster && claim["previousDesiredStatus"] != "paused" && (root.LiveRelease != nil || rt != nil) {
		if root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || number(claim["liveRelease"]) != int64(*root.LiveRelease) {
			return invalid("release")
		}
		got, err := adminapi.RetirementHeartbeat(rt, *root.LiveRelease, 0)
		if err != nil {
			return err
		}
		expected := nestedMap(claim, "liveRuntimeIdentity")
		if expected != nil && (got == nil || number(got["startedAt"]) != number(expected["startedAt"]) || got["version"] != expected["version"] || got["openclawVersion"] != expected["openclawVersion"]) {
			return invalid("heartbeat")
		}
	}
	var withoutComputer bool
	if rt != nil && value(rt.Runtime) == "gce-vm" {
		if isCandidate {
			if owner == nil || (!expiredCandidate && claim["previousDesiredStatus"] != "paused") || rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || rt.VMStopOnPark != nil || rt.VMInstance != nil && rt.VMInstance["ownerUid"] != owner.UID {
				return invalid("guest")
			}
		} else {
			healthy := !vmhealth.BootRecoveryBlocked(rt) || closingOwnerPoweredOff(owner, rt) || !vmhealth.SuspendedCheckpointBlocked(rt) && onlyParkOwner(rt, value(root.BuilderSlug))
			if !healthy {
				if healthy, err = recoveredBeforeServing(ctx, tx, root, rt, owner, textField(op.Input, "reason")); err != nil {
					return err
				}
			}
			if !healthy {
				if healthy, err = updateRolledBack(ctx, tx, root, rt, owner); err != nil {
					return err
				}
			}
			if owner == nil || root.GatewayClass != "isolated" || claim["previousDesiredStatus"] != "paused" || rt.VMHome["returnOperationId"] != nil || rt.VMHome["checkpointRequestedAt"] != nil || rt.VMHome["parkRequestedAt"] != nil || !healthy || rt.VMStopOnPark != nil || rt.VMInstance != nil && rt.VMInstance["ownerUid"] != owner.UID {
				return invalid("guest")
			}
			absent := adminapi.ClosingWithoutComputer(owner, rt)
			if !absent && rt.VM == nil {
				recoveredNoVM, err := adminapi.RecoveredWithoutComputer(ctx, tx, root, owner, rt)
				if err != nil {
					return err
				}
				absent = recoveredNoVM
			}
			if !absent && rt.VM == nil && rt.VMInstance == nil {
				if absent, err = adminapi.ReplacedComputer(ctx, tx, id, owner); err != nil {
					return err
				}
			}
			withoutComputer = absent
			if rt.VM == nil && !absent {
				if owner.Home.HomeArchive["phase"] != "archived" || owner.Home.HomeArchive["gatewayId"] != id || rt.VMInstance != nil {
					return invalid("archive")
				}
				if err := adminapi.ArchivedHomeProof(ctx, tx, owner); err != nil {
					return err
				}
			}
			replaced := replacedComputer(rt)
			if replaced && closingReplacedHome(owner, rt) == nil {
				return invalid("replaced computer")
			}
			if c := owner.Home.Computer; c != nil && !absent && !replaced && (c["gatewayId"] != id || c["instanceId"] != rt.VM["instanceId"]) {
				return invalid("computer")
			}
		}
	}
	r.root, r.rt, r.user, r.rebuildCandidate, r.withoutComputer = root, rt, owner, isCandidate, withoutComputer
	return nil
}

func (d *deploymentReconciler) retirementVM(ctx context.Context, r retirement) (map[string]any, error) {
	if replacedComputer(r.rt) && (value(r.rt.Runtime) != "gce-vm" || r.rt.VM == nil) {
		return nil, errors.New("replaced computer has no record")
	}
	if r.rt == nil || value(r.rt.Runtime) != "gce-vm" {
		return nil, nil
	}
	rt, root := r.rt, r.root
	if r.withoutComputer || adminapi.ClosingWithoutComputer(r.user, rt) {
		vm, err := d.unrecordedComputer(ctx, r.user.UID, root.GatewayID)
		if err == nil && vm != nil {
			err = errors.New("unrecorded computer still exists")
		}
		return nil, err
	}
	if rt.VM == nil && r.user != nil && r.user.Home.HomeArchive["phase"] == "archived" && r.user.Home.HomeArchive["gatewayId"] == root.GatewayID {
		if e := adminapi.ArchivedHomeProof(ctx, d.store, r.user); e != nil {
			return nil, e
		}
		provider, ok := d.vm.(interface {
			VerifyOwnedSnapshot(context.Context, string, map[string]any) error
		})
		if !ok {
			return nil, errors.New("unable to verify archived home")
		}
		return nil, provider.VerifyOwnedSnapshot(ctx, r.user.UID, nestedMap(r.user.Home.HomeArchive, "snapshot"))
	}
	name, zone, id := textField(rt.VM, "instanceName"), textField(rt.VM, "zone"), textField(rt.VM, "instanceId")
	uid := value(root.OwnerUID)
	invalid := errors.New("parked guest identity changed or power not off")
	disks, ok := d.vm.(diskVerifier)
	if !ok || name == "" || zone == "" || !guestID.MatchString(id) || uid == "" || r.user == nil || r.user.Home.HomeDisk == nil {
		return nil, invalid
	}
	home, replaced := r.user.Home.HomeDisk, replacedComputer(rt)
	if replaced {
		home = closingReplacedHome(r.user, rt)
	}
	vm, err := d.vm.Get(ctx, zone, name)
	if err != nil {
		return nil, err
	}
	if vm == nil || vm.ID != id || vm.Name != name || vm.Zone != zone || vm.Metadata["gateway-id"] != root.GatewayID || vm.Metadata["octogee-owner-uid"] != uid || vm.Labels["octogee-owner-uid"] != strings.ToLower(uid) || vm.Status != "SUSPENDED" && vm.Status != "TERMINATED" && vm.Status != "STOPPED" {
		return nil, invalid
	}
	if replaced && (!d.computerPurpose(*vm, uid, root.GatewayID) || !d.computerLabels(*vm, root.GatewayID)) {
		return nil, invalid
	}
	proof, err := disks.VerifiedGuestDisks(ctx, *vm, uid, root.GatewayID)
	if err != nil {
		return nil, err
	}
	if proof.Home["id"] == nil || proof.Home["id"] != home["id"] || proof.Home["source"] != home["source"] {
		return nil, invalid
	}
	if replaced {
		return map[string]any{"instanceId": id, "instanceName": name, "zone": zone, "gatewayId": root.GatewayID, "home": home}, nil
	}
	last := nestedMap(rt.VMHome, "lastCheckpoint")
	checkpoint := map[string]any{"outcome": "stale", "requestedAt": nil, "completedAt": nil}
	if last["instanceId"] == id && number(last["completedAt"]) > 0 {
		checkpoint["completedAt"] = last["completedAt"]
	}
	return map[string]any{"instanceId": id, "instanceName": name, "zone": zone, "gatewayId": root.GatewayID, "vmSpec": rt.VMSpec, "parkedAt": rt.VM["updatedAt"], "checkpoint": checkpoint}, nil
}

// cleanupSleepSnapshot removes any external snapshot artifact via
// SandboxSleepDriver.DeleteSnapshot and confirms clearance in PostgreSQL via
// SleepState.ClearSnapshotRef before SleepState.DeleteRow / Gateways.DeleteRoot.
func (d *deploymentReconciler) cleanupSleepSnapshot(ctx context.Context, gatewayID string) error {
	ss, err := d.readSleepState(ctx, gatewayID)
	if err != nil || ss == nil {
		return err
	}
	drv := d.sleepDriver
	if ss.SleepDriver == platformstate.SleepDriverWarmPoolGCS {
		warm, ok := drv.(*sleepdriver.WarmPoolGCSDriver)
		if !ok {
			return fmt.Errorf("cannot erase warm homes for %s without warm-pool-gcs", gatewayID)
		}
		if err := warm.DeleteGatewayArchives(ctx, gatewayID, value(ss.SnapshotRef)); err != nil {
			return err
		}
		if value(ss.SnapshotRef) != "" {
			return d.store.SleepState.ClearSnapshotRef(ctx, gatewayID)
		}
		return nil
	}
	if ss.SnapshotRef == nil || *ss.SnapshotRef == "" {
		return nil
	}
	if drv == nil {
		if ss.SleepDriver == platformstate.SleepDriverNoop || ss.SleepDriver == "" {
			drv = sleepdriver.NewNoopDriver()
		} else {
			return fmt.Errorf("cannot delete snapshot %q for gateway %s: sleep driver %q unavailable", *ss.SnapshotRef, gatewayID, ss.SleepDriver)
		}
	}
	var snapRelease int64
	if ss.SnapshotRelease != nil {
		snapRelease = *ss.SnapshotRelease
	}
	var snapHash string
	if ss.SnapshotPayloadHash != nil {
		snapHash = *ss.SnapshotPayloadHash
	}
	target := sleepdriver.GatewaySleepTarget{
		GatewayID:   gatewayID,
		Namespace:   d.gatewayNS(),
		Release:     snapRelease,
		PayloadHash: snapHash,
		SleepEpoch:  ss.SleepEpoch,
		WakeMode:    ss.WakeMode,
	}
	ref := sleepdriver.SnapshotRef{
		Driver:      ss.SleepDriver,
		ID:          *ss.SnapshotRef,
		PayloadHash: snapHash,
		Release:     snapRelease,
	}
	if err := drv.DeleteSnapshot(ctx, target, ref); err != nil {
		return fmt.Errorf("delete sleep snapshot for %s: %w", gatewayID, err)
	}
	if d.store != nil && d.store.SleepState != nil {
		if err := d.store.SleepState.ClearSnapshotRef(ctx, gatewayID); err != nil {
			var missing *platformstate.MissingRecordError
			if !errors.As(err, &missing) {
				return fmt.Errorf("clear sleep snapshot ref for %s: %w", gatewayID, err)
			}
		}
	}
	return nil
}

func emitRetirementFailed(emit func(string), op platformstate.OperationRecord, stage string, err error) {
	if emit == nil {
		return
	}
	payload := map[string]any{
		"schema":      "octogee.retirement.v1",
		"severity":    "ERROR",
		"recordType":  "retirement_failed",
		"message":     "[retire-gateway] " + stage + " failed",
		"gatewayId":   textField(op.Input, "gatewayId"),
		"stage":       stage,
		"operationId": op.ID,
	}
	if err != nil {
		payload["error"] = err.Error()
	}
	body, _ := json.Marshal(payload)
	emit(string(body))
}

func (d *deploymentReconciler) verifyRetirementVM(ctx context.Context, r retirement, stage *string) (map[string]any, error) {
	if stage != nil {
		*stage = "retirement-vm"
	}
	return d.retirementVM(ctx, r)
}

func (d *deploymentReconciler) retireGateway(ctx context.Context, op platformstate.OperationRecord) error {
	now := func() int64 { return d.now().UnixMilli() }
	stage := "authority"
	finish := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		emitRetirementFailed(d.emit, op, stage, err)
		return d.store.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "failed", "error": err.Error(), "completedAt": now(), "lastProgressAt": now()}, opFence(op))
	}
	var r retirement
	authority := func() error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.retire-fence", ReadOnly: true}, func(tx *platformstate.Store) error { return r.check(ctx, tx, op) })
	}
	if err := authority(); err != nil {
		return finish(err)
	}
	id := r.root.GatewayID
	namespaces := d.gatewayNamespaces()
	if d.k8s == nil || d.runner == nil || len(namespaces) == 0 {
		return finish(errors.New("retirement services unavailable"))
	}
	var external *kube.ModelKeySecretEnsurer
	switch d.env["SECRET_STORE_BACKEND"] {
	case "", "postgres":
		// The final transaction retires PostgreSQL sources and broker grants.
	case "secret-manager":
		project := d.env["GCP_PROJECT_ID"]
		if project == "" || project != d.env["GOOGLE_CLOUD_PROJECT"] {
			return finish(errors.New("retirement secret project unavailable"))
		}
		keys, err := d.modelKeyEnsurer()
		if err != nil {
			return finish(err)
		}
		external = keys
	default:
		return finish(errors.New("unsupported retirement secret backend"))
	}
	if r.rebuildCandidate {
		stage = "rebuild-candidate-vm"
		if err := d.deleteRebuildCandidateVM(ctx, r, authority); err != nil {
			return finish(err)
		}
	} else if _, err := d.verifyRetirementVM(ctx, r, &stage); err != nil {
		return finish(err)
	}
	source := *r.root
	source.DesiredStatus = textField(source.RetirementClaim, "previousDesiredStatus")
	source.RetirementClaim = nil
	stage = "store-scope"
	scoped, err := resolveStore(source, r.user, d.env)
	if err != nil {
		return finish(err)
	}
	stage = "pod-observation"
	obs, err := d.observeRetirementPods(ctx, id)
	if err != nil {
		return finish(err)
	}
	var pod kube.GatewayPodDiagnostic
	switch {
	case obs.Status == kube.PodStatusMissing && obs.TotalPods == 0:
	case (source.DesiredStatus != "paused" || source.GatewayClass == "isolated" && r.rt != nil && value(r.rt.Runtime) == "cluster") && obs.TotalPods == 1 && len(obs.Pods) == 1 && value(obs.Pods[0].UID) != "" && obs.Pods[0].Name != "":
		pod = obs.Pods[0]
	default:
		return finish(errors.New("ambiguous gateway pods before retirement"))
	}
	if err := authority(); err != nil {
		return finish(err)
	}
	stage = "helm-uninstall"
	if err := d.removeRetiredInstances(ctx, id); err != nil {
		return finish(fmt.Errorf("helm uninstall failed: %w", err))
	}
	if pod.Name != "" && value(pod.UID) != "" && strings.HasPrefix(pod.Name, "octogee-warm-") && d.k8s != nil {
		for _, ns := range d.gatewayNamespaces() {
			if err := d.k8s.DeleteOwnedWarmPod(ctx, ns, pod.Name, value(pod.UID), id); err != nil {
				return finish(fmt.Errorf("warm pod deletion failed: %w", err))
			}
		}
	}
	stage = "pod-observation"
	r.removedPod = pod
	if err := authority(); err != nil {
		return finish(err)
	}
	if err := d.awaitRetirementPods(ctx, id, value(pod.UID), authority); err != nil {
		return finish(err)
	}
	// Once the retiring pod is gone, require an empty observation and
	// current authority again before every cleanup action.
	check := func() error {
		if err := d.awaitRetirementPods(ctx, id, "", nil); err != nil {
			return err
		}
		return authority()
	}
	stage = "store-revocation"
	if err := scoped.retire(ctx, check); err != nil {
		return finish(fmt.Errorf("gateway store retirement failed: %w", err))
	}
	resources := [][2]string{
		{"Secret", kube.DefaultGatewayAuthSecretName(id)},
		{"OwnedSecret", kube.DefaultGatewayTurnCapabilitySecretName(id)},
	}
	if customTurnSecret := d.effectiveCustomTurnCapabilitySecretName(op, id); customTurnSecret != "" {
		resources = append(resources, [2]string{"OwnedSecret", customTurnSecret})
	}
	if external != nil {
		stage = "source-cleanup"
		if err := check(); err != nil {
			return finish(err)
		}
		if _, err := external.Source.DeleteSecret(ctx, kube.DefaultGatewayAuthSecretName(id)); err != nil {
			return finish(errors.New("gateway auth source retirement failed"))
		}
		// Sync(false) revokes the issuer grant and removes the model source
		// and Kubernetes projection, checking custody before each mutation.
		for _, ns := range namespaces {
			if _, err := external.Sync(ctx, ns, id, value(source.OwnerUID), false, check); err != nil {
				return finish(err)
			}
		}
	} else {
		resources = append(resources, [2]string{"Secret", kube.DefaultModelKeySecretName(id)})
	}
	resources = append(resources, [2]string{"ServiceAccount", helm.ReleaseNameForGateway(id)})
	if op.Input["retainData"] != true {
		resources = append(resources, [2]string{"PersistentVolumeClaim", "octogee-gateway-" + id + "-data"})
	}
	stage = "resources"
	if err := d.cleanupRetiredResourcesAndSA(ctx, id, source.GatewayClass == "isolated", resources, op.Input["retainServiceAccount"] == true, check, &stage); err != nil {
		return finish(err)
	}
	stage = "sleep-snapshot"
	if err := d.cleanupSleepSnapshot(ctx, id); err != nil {
		return finish(err)
	}
	var parked map[string]any
	if !r.rebuildCandidate {
		var err error
		parked, err = d.verifyRetirementVM(ctx, r, &stage)
		if err != nil {
			return finish(err)
		}
	}
	if err := check(); err != nil {
		return finish(err)
	}
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "controller.retire-complete"}, func(tx *platformstate.Store) error {
		if err := r.check(ctx, tx, op); err != nil {
			return err
		}
		at := now()
		if err := tx.Access.RetireGatewaySecrets(ctx, id, at); err != nil {
			return err
		}
		output := map[string]any{"gatewayId": id, "retirementClaimVersion": op.Input["retirementClaimVersion"], "ownerUid": value(r.root.OwnerUID), "parked": parked}
		if replacedComputer(r.rt) {
			if parked["home"] == nil {
				return errors.New("replaced computer was not verified")
			}
			parked["parkedAt"] = at
			output["parked"], output["replacedComputer"] = nil, parked
		} else if parked != nil && r.user.Home.Computer == nil {
			if err := tx.Users.Patch(ctx, r.user.UID, map[string]any{"home": map[string]any{"computer": parked}}, &platformstate.UserFence{Revision: r.user.Revision}); err != nil {
				return err
			}
		}
		if err := tx.Gateways.DeleteVMRuntime(ctx, id); err != nil {
			return err
		}
		if tx.SleepState != nil {
			if err := tx.SleepState.DeleteRow(ctx, id); err != nil {
				return err
			}
		}
		if r.rt != nil {
			if err := tx.FleetRegistry.Delete(ctx, id); err != nil {
				return err
			}
		}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": at, "lastProgressAt": at, "output": output}, opFence(op))
	})
}

func (d *deploymentReconciler) removeRetiredInstances(ctx context.Context, id string) error {
	for _, ns := range d.gatewayNamespaces() {
		if err := d.runner.RemoveInstance(ctx, ns, id); err != nil {
			return err
		}
	}
	return nil
}

type retirementCustodyError struct {
	err error
}

func (e *retirementCustodyError) Error() string { return e.err.Error() }
func (e *retirementCustodyError) Unwrap() error { return e.err }

func (d *deploymentReconciler) cleanupRetiredResourcesAndSA(ctx context.Context, id string, isolated bool, resources [][2]string, retainSA bool, check func() error, stage *string) error {
	var cleanupErrs []error
	if err := d.deleteRetiredResources(ctx, id, isolated, resources, check, stage); err != nil {
		var custodyErr *retirementCustodyError
		if errors.As(err, &custodyErr) {
			return custodyErr.err
		}
		cleanupErrs = append(cleanupErrs, err)
	}
	if !retainSA && d.env["GKE_WORKLOAD_IDENTITY_PROJECT"] != "none" {
		if err := d.teardownGSA(ctx, id, check); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	return errors.Join(cleanupErrs...)
}

func (d *deploymentReconciler) deleteRetiredResources(ctx context.Context, id string, isolated bool, resources [][2]string, check func() error, stage *string) error {
	var errs []error
	homeDeleteFailed := false
	for _, ns := range d.gatewayNamespaces() {
		handledSecrets := make(map[string]struct{}, len(resources))
		for _, resource := range resources {
			if check != nil {
				if err := check(); err != nil {
					return &retirementCustodyError{err: err}
				}
			}
			if resource[0] == "PersistentVolumeClaim" && isolated {
				if stage != nil {
					*stage = "home-delete"
				}
				if err := d.k8s.DeleteOwnedPodHome(ctx, ns, id); err != nil {
					homeDeleteFailed = true
					errs = append(errs, err)
				} else if stage != nil && !homeDeleteFailed {
					*stage = "resources"
				}
				continue
			}
			if resource[0] == "OwnedSecret" {
				handledSecrets[resource[1]] = struct{}{}
				if err := d.k8s.DeleteOwnedGatewaySecret(ctx, ns, resource[1], id); err != nil {
					errs = append(errs, err)
				}
				continue
			}
			if resource[0] == "Secret" {
				handledSecrets[resource[1]] = struct{}{}
			}
			if err := d.k8s.DeleteObservedResource(ctx, resource[0], ns, resource[1]); err != nil {
				errs = append(errs, err)
			}
		}
		// Discover any gateway-owned custom turn capability signing Secrets by
		// label selector so retirement still removes them when operation input
		// and environment variables do not specify the custom Secret name.
		if id != "" {
			listed, listErr := d.k8s.ListResources(ctx, "v1", "Secret", ns, kube.GatewayTurnCapabilitySecretLabelSelector(id))
			if listErr != nil {
				if !kube.IsNotFoundError(listErr) {
					errs = append(errs, listErr)
				}
			} else if listed != nil {
				for _, item := range listed.Items {
					name := strings.TrimSpace(item.Metadata.Name)
					if name == "" {
						continue
					}
					if _, already := handledSecrets[name]; already {
						continue
					}
					if check != nil {
						if err := check(); err != nil {
							return &retirementCustodyError{err: err}
						}
					}
					handledSecrets[name] = struct{}{}
					if err := d.k8s.DeleteOwnedGatewaySecret(ctx, ns, name, id); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}
	}
	if homeDeleteFailed && stage != nil {
		*stage = "home-delete"
	}
	return errors.Join(errs...)
}

func (d *deploymentReconciler) effectiveCustomTurnCapabilitySecretName(op platformstate.OperationRecord, gatewayID string) string {
	candidates := []string{
		textField(op.Input, "turnCapabilitySecretName"),
		d.env["TURN_CAPABILITY_SECRET_NAME"],
		d.env["GATEWAY_TURN_CAPABILITY_SECRET_NAME"],
	}
	defaultName := kube.DefaultGatewayTurnCapabilitySecretName(gatewayID)
	for _, raw := range candidates {
		name := strings.TrimSpace(raw)
		if name != "" && name != defaultName {
			return name
		}
	}
	return ""
}

func retirementPodStatusSeverity(status kube.GatewayPodDiagnosticsStatus) int {
	switch status {
	case kube.PodStatusMissing:
		return 0
	case kube.PodStatusReady:
		return 1
	case kube.PodStatusNotReady:
		return 2
	default:
		return 3
	}
}

func (d *deploymentReconciler) observeGatewayPods(ctx context.Context, id string) (kube.GatewayPodDiagnostics, error) {
	if d.k8s == nil {
		return kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}, errors.New("gateway namespace unavailable")
	}
	namespaces := d.gatewayNamespaces()
	if len(namespaces) == 0 {
		if ns := strings.TrimSpace(d.k8s.Namespace); ns != "" {
			return d.k8s.ObserveGatewayPodsInNamespace(ctx, ns, id)
		}
		return kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}, errors.New("gateway namespace unavailable")
	}
	if len(namespaces) == 1 {
		return d.k8s.ObserveGatewayPodsInNamespace(ctx, namespaces[0], id)
	}
	var merged kube.GatewayPodDiagnostics
	merged.Status = kube.PodStatusMissing
	for _, ns := range namespaces {
		obs, err := d.k8s.ObserveGatewayPodsInNamespace(ctx, ns, id)
		if err != nil {
			return kube.GatewayPodDiagnostics{Status: kube.PodStatusUnknown}, err
		}
		if obs.TotalPods == 0 && obs.Status == kube.PodStatusMissing {
			continue
		}
		merged.TotalPods += obs.TotalPods
		merged.ReadyPods += obs.ReadyPods
		merged.TotalRestarts += obs.TotalRestarts
		merged.SpotPods += obs.SpotPods
		merged.OnDemandPods += obs.OnDemandPods
		merged.UnknownCapacityPods += obs.UnknownCapacityPods
		merged.Pods = append(merged.Pods, obs.Pods...)
		merged.ReplicaSets = append(merged.ReplicaSets, obs.ReplicaSets...)
		if retirementPodStatusSeverity(obs.Status) > retirementPodStatusSeverity(merged.Status) {
			merged.Status = obs.Status
		}
	}
	if merged.TotalPods > 0 && merged.ReadyPods < merged.TotalPods && merged.Status == kube.PodStatusReady {
		merged.Status = kube.PodStatusNotReady
	}
	return merged, nil
}

func (d *deploymentReconciler) observeRetirementPods(ctx context.Context, id string) (kube.GatewayPodDiagnostics, error) {
	return d.observeGatewayPods(ctx, id)
}

// A foreground Helm uninstall can return while a terminating pod is
// still visible. Recheck custody on each poll. Never wait out an active
// or replacement workload, and never infer absence from a partial list.
func (d *deploymentReconciler) awaitRetirementPods(ctx context.Context, id, retiringUID string, check func() error) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	waiting := false
	for {
		obs, err := d.observeRetirementPods(ctx, id)
		if err != nil {
			return err
		}
		if obs.TotalPods == 0 && obs.Status == kube.PodStatusMissing {
			return nil
		}
		if retiringUID == "" || obs.Status != kube.PodStatusNotReady || len(obs.Pods) != 1 || obs.TotalPods != 1 || value(obs.Pods[0].UID) != retiringUID || !obs.Pods[0].Deleting {
			return errors.New("unexpected gateway pod during retirement")
		}
		if waiting {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		waiting = true
		if err := check(); err != nil {
			return err
		}
	}
}

func (d *deploymentReconciler) teardownGSA(ctx context.Context, id string, check func() error) error {
	project := d.env["GOOGLE_CLOUD_PROJECT"]
	if project == "" || project != d.env["GCP_PROJECT_ID"] || project != d.env["GKE_WORKLOAD_IDENTITY_PROJECT"] || d.registry == nil || d.registry.tokens == nil || d.registry.client == nil {
		return errors.New("gateway service account project is unavailable")
	}
	token, err := d.registry.tokens.AccessToken(ctx)
	if err != nil {
		return err
	}
	name := helm.ReleaseNameForGateway(id) + "@" + project + ".iam.gserviceaccount.com"
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, "https://iam.googleapis.com/v1/projects/"+url.PathEscape(project)+"/serviceAccounts/"+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if err := check(); err != nil {
		return err
	}
	resp, err := d.registry.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 404 && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
		return fmt.Errorf("gateway service account retirement returned HTTP %d", resp.StatusCode)
	}
	return nil
}

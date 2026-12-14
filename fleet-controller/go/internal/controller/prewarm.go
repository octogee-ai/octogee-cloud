package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type guestUpdater interface {
	diskVerifier
	PublishGuestImage(context.Context, compute.VmDescription, string, string, string) error
}
type parkedGuest struct {
	root       platformstate.GatewayRoot
	runtime    platformstate.FleetRegistryRecord
	owner      platformstate.PlatformUserRecord
	assignment platformstate.GatewayAssignment
	bundle     map[string]any
	revision   string
}

var guestID = regexp.MustCompile("^[1-9][0-9]{0,19}$")

func readParkedGuest(ctx context.Context, tx *platformstate.Store, op platformstate.OperationRecord, now int64) (parkedGuest, error) {
	var s parkedGuest
	id, uid := textField(op.Input, "gatewayId"), textField(op.Input, "uid")
	invalid := errors.New("retained guest or operation authority changed")
	current, err := tx.Journal.GetOperation(ctx, op.ID)
	if err != nil {
		return s, err
	}
	payload := nestedMap(op.Input, "payload")
	if current == nil || current.Revision != op.Revision || id == "" || uid == "" || value(op.InputUID) != uid || value(op.GatewayID) != id || op.CancellationRequestedAt != nil || op.SupersededBy != nil || op.Kind != "prewarm-gateway" || op.Input["mode"] != "guest-release" || !adminapi.SameGuestImages(payload, payload) {
		return s, invalid
	}
	root, err := tx.Gateways.GetRoot(ctx, id)
	if err != nil {
		return s, err
	}
	owner, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return s, err
	}
	if !adminapi.ParkedCandidate(root, owner, uid) || root.LiveRelease == nil || root.BuilderSlug == nil || value(owner.Slug) != *root.BuilderSlug || root.Allocation.Generation < 1 || int64(root.Allocation.Generation) != number(op.Input["generation"]) || root.Allocation.EphemeralHomeGiB != nil || owner.Gateway == nil || !owner.Admitted || owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "active" || owner.Home.HomeDisk == nil || len(owner.Home.HomeErasure) > 0 {
		return s, invalid
	}
	f := owner.Fences
	if f.Migration != nil || f.ComputerRecovery != nil || f.RuntimeReset != nil || f.RestoreFence != nil || f.SourceTransferFence != nil {
		return s, invalid
	}
	if op.Input["environmentRollout"] == true {
		selected, err := adminapi.HasDurableSelection(ctx, tx, uid)
		if err != nil {
			return s, err
		}
		if selected {
			return s, errors.New("durable release selection takes precedence")
		}
	}
	l := owner.ActivationLease
	operator := textField(op.Input, "operatorMove")
	if operator != "" {
		if checkVMStorage(*root, owner) != nil || !strings.HasPrefix(root.Allocation.LeaseID, "operator-") ||
			op.Input["leaseId"] != root.Allocation.LeaseID || owner.OpenClaw.ManagedBy != "operator" || owner.Fences.PendingNativeSchedulerRetirement != nil ||
			len(l) > 0 && (l["status"] != "parked" || l["pendingDemand"] != nil) || op.Input["fromGatewayId"] != owner.Gateway.GatewayID {
			return s, invalid
		}
	} else {
		switch l["status"] {
		case "parked":
			if l["targetGatewayId"] != id || number(l["generation"]) != int64(root.Allocation.Generation) || l["leaseId"] != root.Allocation.LeaseID {
				return s, invalid
			}
		case "requested":
			if number(l["generation"]) != int64(root.Allocation.Generation+1) || l["targetGatewayId"] != nil || l["sourceGatewayId"] != owner.Gateway.GatewayID {
				return s, invalid
			}
		default:
			return s, invalid
		}
	}
	source, err := tx.Gateways.GetRoot(ctx, owner.Gateway.GatewayID)
	if err != nil {
		return s, err
	}
	if source == nil || source.GatewayClass != "shared" || source.RetirementClaim != nil || source.RuntimeRestartFence != nil || source.LiveRelease == nil || source.DesiredRelease != *source.LiveRelease {
		return s, invalid
	}
	// Draining removes the source from placement. Its serving owner cannot
	// migrate until an existing background prewarm has parked the same VM.
	// Keep the original source ID, epoch and no-conflicting-work checks below.
	finishingRollout := source.DesiredStatus == "draining" && op.Status == "running" && op.Input["environmentRollout"] == true && op.Input["operatorMove"] == nil
	if source.DesiredStatus != "running" && !finishingRollout {
		return s, invalid
	}
	assignments, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return s, err
	}
	if len(assignments) != 1 || assignments[0].GatewayID != source.GatewayID || assignments[0].State != "serving" || assignments[0].Slug != *root.BuilderSlug {
		return s, invalid
	}
	s.assignment = assignments[0]
	occupants, err := tx.Gateways.ListAssignments(ctx, id, 0)
	if err != nil {
		return s, err
	}
	if len(occupants) != 0 {
		return s, errors.New("parked gateway has assignments")
	}
	ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "", []string{"pending", "running"})
	if err != nil {
		return s, err
	}
	if operator != "" && len(ops) != 2 {
		return s, invalid
	}
	for _, other := range ops {
		if operator != "" && other.ID == operator && other.Kind == "migrate-user" && other.Status == "pending" && other.CancellationRequestedAt == nil &&
			other.Input["awaitGuestRelease"] == op.ID && other.Input["uid"] == uid && other.Input["source"] == "operator-isolated-gateway" && other.Input["toGatewayId"] == id &&
			other.Input["fromGatewayId"] == source.GatewayID && number(op.Input["sourceAssignmentEpoch"]) == int64(s.assignment.Epoch) {
			continue
		}
		if other.ID != op.ID {
			return s, errors.New("another operation holds the guest")
		}
	}
	rt, err := tx.FleetRegistry.Get(ctx, id)
	if err != nil {
		return s, err
	}
	if rt == nil || operator != "" && rt.VM["instanceId"] != op.Input["instanceId"] || value(rt.Runtime) != "gce-vm" || rt.VMStopOnPark != nil || rt.VMInstance["ownerUid"] != uid || rt.VMInstance["builderSlug"] != *root.BuilderSlug || !guestID.MatchString(textField(rt.VM, "instanceId")) || rt.Release != *root.LiveRelease {
		return s, invalid
	}
	if vmhealth.BootRecoveryBlocked(rt) {
		if op.Status != "pending" && op.Output["prewarmState"] != "booting" {
			return s, invalid
		}
		valid, e := adminapi.FrozenReturn(ctx, tx, root, rt, owner, now)
		if e != nil {
			return s, e
		}
		if !valid {
			return s, invalid
		}
	}
	s.bundle, s.revision, err = tx.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return s, err
	}
	if s.bundle == nil || s.revision == "" || s.bundle["homeRestoreCheckpoint"] != nil || s.bundle["gatewayId"] != id || nestedMap(s.bundle, "builderIdentity")["ownerUid"] != uid {
		return s, invalid
	}
	if op.Status == "pending" {
		if root.DesiredStatus != "paused" || root.DesiredRelease != *root.LiveRelease || rt.VM["status"] != "SUSPENDED" || op.StartedAt != nil || op.Output != nil {
			return s, invalid
		}
	} else {
		o := op.Output
		if op.Status != "running" || op.StartedAt == nil || o["retainedVersion"] != "1" || o["previousInstanceId"] != rt.VM["instanceId"] || o["sourceGatewayId"] != source.GatewayID || number(o["sourceAssignmentEpoch"]) != int64(s.assignment.Epoch) || number(o["release"]) != int64(root.DesiredRelease) || root.UpdatedBy != op.ID {
			return s, invalid
		}
		rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		if err != nil {
			return s, err
		}
		if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(payload) || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) || o["bundleHash"] != helm.CanonicalFingerprint(s.bundle) {
			return s, invalid
		}
		switch o["prewarmState"] {
		case "booting":
			if root.DesiredStatus != "running" || int64(*root.LiveRelease) != number(o["previousRelease"]) {
				return s, invalid
			}
		case "parking":
			if root.DesiredStatus != "paused" || root.DesiredRelease != *root.LiveRelease || number(o["guestVerifiedAt"]) < *op.StartedAt {
				return s, invalid
			}
		default:
			return s, invalid
		}
	}
	s.root, s.runtime, s.owner = *root, *rt, *owner
	return s, nil
}
func (d *deploymentReconciler) guestAuthority(ctx context.Context, op platformstate.OperationRecord, expect *parkedGuest, apply func(*platformstate.Store, parkedGuest) error) error {
	return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "isolated-gateway.prewarm", ReadOnly: apply == nil}, func(tx *platformstate.Store) error {
		s, err := readParkedGuest(ctx, tx, op, d.now().UnixMilli())
		if err != nil {
			return err
		}
		if expect.root.GatewayID == "" {
			*expect = s
			return nil
		}
		if s.root.Revision != expect.root.Revision || s.assignment.Revision != expect.assignment.Revision || s.revision != expect.revision || !reflect.DeepEqual(s.owner.Home.HomeDisk, expect.owner.Home.HomeDisk) || s.runtime.VM["instanceId"] != expect.runtime.VM["instanceId"] {
			return errors.New("guest identity changed during observation")
		}
		if apply == nil {
			return nil
		}
		return apply(tx, s)
	})
}
func (d *deploymentReconciler) startGuest(ctx context.Context, s parkedGuest, op platformstate.OperationRecord, disks map[string]any) error {
	root := s.root
	id := root.GatewayID
	payload := nestedMap(op.Input, "payload")
	before, err := d.store.Gateways.GetRelease(ctx, id, *root.LiveRelease)
	if err != nil {
		return err
	}
	if before == nil || before.PayloadHash != helm.CanonicalFingerprint(before.Payload) {
		return errors.New("missing parked release")
	}
	if s.owner.ActivationLease["status"] == "requested" {
		return errors.New("requested placement supersedes background prewarm")
	}
	root.DesiredStatus = "running"
	hash := helm.CanonicalFingerprint(payload)
	if before.PayloadHash != hash {
		root.DesiredRelease = root.LatestRelease + 1
	}
	rel := &platformstate.GatewayRelease{GatewayID: id, Release: root.DesiredRelease, Payload: payload, PayloadHash: hash}
	opts, _, err := d.releaseOptions(ctx, root, rel)
	if err != nil {
		return err
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	bundle, err := d.renderVMRelease(ctx, root, &s.runtime, &s.owner, opts, bridge, s.bundle)
	if err != nil {
		return err
	}
	if err = verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
		return err
	}
	now := d.now().UnixMilli()
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		if op.Input["operatorMove"] == nil && live.owner.ActivationLease["status"] != "parked" || live.runtime.VM["status"] != "SUSPENDED" || live.owner.Revision != s.owner.Revision {
			return errors.New("guest demand changed")
		}
		if before.PayloadHash != hash {
			note := "Parked computer prewarm"
			_, err := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: root.LatestRelease, CreatedAt: now, CreatedBy: op.ID, SourceRelease: root.LiveRelease, Note: &note, Payload: payload, PayloadHash: hash, Activate: true, UpdatedBy: op.ID})
			if err != nil {
				return err
			}
		}
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running", "updatedBy": op.ID, "updatedAt": now}, &platformstate.GatewayRootFence{LatestRelease: &root.DesiredRelease, DesiredStatuses: []string{"paused"}}); err != nil {
			return err
		}
		if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
			return err
		}
		instance := maps.Clone(live.runtime.VMInstance)
		maps.Copy(instance, deploymentInstance(opts, root))
		// A frozen return remains suspended until recordVM confirms resume.
		if vmhealth.BootRecoveryBlocked(&live.runtime) {
			instance["replicas"] = 0
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
			return err
		}
		out := map[string]any{"retainedVersion": "1", "bundleHash": helm.CanonicalFingerprint(bundle), "prewarmState": "booting", "previousInstanceId": live.runtime.VM["instanceId"], "release": root.DesiredRelease, "previousRelease": *root.LiveRelease, "sourceGatewayId": s.assignment.GatewayID, "sourceAssignmentEpoch": s.assignment.Epoch, "guestDisks": disks}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "running", "startedAt": now, "firstStartedAt": now, "lastProgressAt": now, "output": out}, opFence(op))
	})
}
func (d *deploymentReconciler) verifyGuest(ctx context.Context, s parkedGuest, op platformstate.OperationRecord, vm *compute.VmDescription, updater guestUpdater) error {
	id := s.root.GatewayID
	payload := nestedMap(op.Input, "payload")
	now := d.now().UnixMilli()
	rel := platformstate.GatewayRelease{Payload: payload}
	held := textField(op.Input, "operatorMove") != "" && heldGuest(s.root, &s.runtime, &rel, s.bundle, now, "")
	ready := func(live parkedGuest) bool {
		if !eligibleVM(live.root, &live.runtime, vm) || number(live.runtime.VMImages["observedAt"]) < *op.StartedAt {
			return false
		}
		if held {
			return heldGuest(live.root, &live.runtime, &rel, live.bundle, now, "")
		}
		return guestReady(live.root, &live.runtime, &rel, live.bundle, now)
	}
	if !ready(s) {
		return nil
	}
	if !net.ParseIP(vm.InternalIP).IsPrivate() {
		return errors.New("invalid guest endpoint")
	}
	if held {
		if d.surge == nil {
			return errors.New("operator prelaunch client unavailable")
		}
		img := isolatedReleaseImage(payload)
		pod := surge.SurgePod{UID: compute.GatewayVMPodName(id, vm.ID), PodIP: vm.InternalIP, GatewayContainerRunning: true, Image: textField(img, "imageRepository") + ":" + textField(img, "imageTag")}
		h, err := d.surge.ReadPodHealth(ctx, pod, id)
		if err != nil {
			return err
		}
		if !validPrelaunch(s.root, pod, h, "") {
			return errors.New("held guest does not match the operator reservation")
		}
	} else {
		client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if d.surge != nil {
			client.Transport = d.surge.Transport
		}
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+net.JoinHostPort(vm.InternalIP, valueOr(d.env["FLEET_CONTROLLER_PORT"], "3003"))+"/surge-ready", nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil
		}
	}
	desired, _ := adminapi.GuestImageRefs(payload)
	if surge.ImmutableImage(vm.Metadata["gateway-image"]) != desired {
		if err := d.guestAuthority(ctx, op, &s, nil); err != nil {
			return err
		}
		if err := updater.PublishGuestImage(ctx, *vm, id, s.owner.UID, desired); err != nil {
			return err
		}
		return nil
	}
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		if !ready(live) {
			return errors.New("guest proof changed")
		}
		output := maps.Clone(op.Output)
		if textField(op.Input, "operatorMove") != "" {
			output["prewarmState"] = "activation-ready"
			output["instanceId"] = vm.ID
			output["guestVerifiedAt"] = live.runtime.VMImages["observedAt"]
			maps.Copy(output, nestedMap(op.Output, "guestDisks"))
			if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": live.root.DesiredRelease, "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: live.root.Revision}); err != nil {
				return err
			}
			if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": live.root.DesiredRelease}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
				return err
			}
			return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "output": output}, opFence(op))
		}
		output["prewarmState"] = "parking"
		output["guestVerifiedAt"] = live.runtime.VMImages["observedAt"]
		instance := maps.Clone(live.runtime.VMInstance)
		instance["replicas"] = 0
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": live.root.DesiredRelease, "desiredStatus": "paused", "updatedAt": now, "updatedBy": op.ID}, &platformstate.GatewayRootFence{Revision: live.root.Revision}); err != nil {
			return err
		}
		if err := tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": live.root.DesiredRelease, "vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.runtime.Revision}); err != nil {
			return err
		}
		step := map[string]any{"name": "verify-prewarmed-computer", "status": "done", "completedAt": now, "detail": fmt.Sprintf("instance=%s bootImage=%s", vm.ID, textField(nestedMap(op.Output, "guestDisks"), "bootImageId"))}
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"lastProgressAt": now, "output": output, "steps": append(op.Steps, step)}, opFence(op))
	})
}
func (d *deploymentReconciler) prewarmGuest(ctx context.Context, op platformstate.OperationRecord) error {
	updater, ok := d.vm.(guestUpdater)
	if !ok {
		return errors.New("retained guest provider unavailable")
	}
	var s parkedGuest
	if err := d.guestAuthority(ctx, op, &s, nil); err != nil {
		return err
	}
	id := s.root.GatewayID
	vm, err := operateVM(ctx, d.vm, s.root, s.runtime, "observe", nil)
	if err != nil {
		return err
	}
	if vm.Status != "RUNNING" && vm.Status != "SUSPENDED" {
		return nil
	}
	proof, err := updater.VerifiedGuestDisks(ctx, *vm, s.owner.UID, id)
	if err != nil {
		return err
	}
	disks := map[string]any{"bootDiskId": proof.BootDiskID, "bootImageId": proof.BootImageID, "homeDiskId": proof.Home["id"]}
	if !guestID.MatchString(proof.BootDiskID) || !guestID.MatchString(proof.BootImageID) || !guestID.MatchString(textField(proof.Home, "id")) || proof.Home["id"] != s.owner.Home.HomeDisk["id"] || proof.Home["source"] != s.owner.Home.HomeDisk["source"] {
		return errors.New("retained disk ownership changed")
	}
	if op.Status == "pending" {
		if vm.Status != "SUSPENDED" {
			return errors.New("waiting for parked guest")
		}
		return d.startGuest(ctx, s, op, disks)
	}
	if !reflect.DeepEqual(disks, op.Output["guestDisks"]) {
		return errors.New("prewarm VM disks changed")
	}
	check := func(ctx context.Context) error { return d.guestAuthority(ctx, op, &s, nil) }
	if op.Output["prewarmState"] == "booting" {
		if vm.Status == "SUSPENDED" {
			if err := check(ctx); err != nil {
				return err
			}
			if err := d.vm.Resume(ctx, vm.Zone, vm.Name); err != nil {
				return err
			}
			return nil
		}
		if s.runtime.VM["status"] != "RUNNING" || s.runtime.VM["internalIp"] != vm.InternalIP || s.runtime.VM["stopReason"] != nil {
			if err := check(ctx); err != nil {
				return err
			}
			return d.recordVM(ctx, s.root, vm, "start")
		}
		return d.verifyGuest(ctx, s, op, vm, updater)
	}
	if vm.Status == "RUNNING" {
		if err := check(ctx); err != nil {
			return err
		}
		return d.vm.Suspend(ctx, vm.Zone, vm.Name)
	}
	if s.runtime.VM["status"] != "SUSPENDED" {
		return d.recordVM(ctx, s.root, vm, "observe")
	}
	return d.guestAuthority(ctx, op, &s, func(tx *platformstate.Store, live parkedGuest) error {
		now := d.now().UnixMilli()
		if !adminapi.GuestInstalled(live.root, &live.runtime, nestedMap(op.Input, "payload"), now) || number(live.runtime.VMImages["observedAt"]) < number(op.Output["guestVerifiedAt"]) {
			return errors.New("suspended guest release is unverified")
		}
		out := maps.Clone(op.Output)
		out["prewarmState"] = "parked"
		if live.owner.ActivationLease["status"] == "requested" {
			out["prewarmState"] = "demand-won"
		}
		out["instanceId"] = vm.ID
		maps.Copy(out, disks)
		return tx.Journal.PatchOperation(ctx, op.ID, map[string]any{"status": "succeeded", "completedAt": now, "lastProgressAt": now, "output": out}, opFence(op))
	})
}

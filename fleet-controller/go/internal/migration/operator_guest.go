package migration

import (
	"context"
	"errors"
	"reflect"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// An ordinary Go return has already retired the scheduler. Its authority
// comes from the previous park and this allocation's completed prewarm.
type operatorGuest struct {
	prior, instance, name, zone, boot, image, disk, source string
}

var errOperatorGuest = errors.New("returned operator guest proof changed")

// The GCE project mount creates a workspace even on a new computer. A
// generation-one lease alone is insufficient: a detached guest can also be
// rebound to a new allocation. Only first boot records this empty-home proof.
func firstOperatorGuest(rt *platformstate.FleetRegistryRecord, op platformstate.OperationRecord, in HandoffRequest, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord) (*operatorGuest, error) {
	if rt.VMHome["parkRequestedAt"] != nil {
		return nil, errors.New("first operator guest proof changed")
	}
	return firstOperatorHome(rt, op, in, target, u)
}

// First boot binds the VM and both disks to the original operation. A
// deletion can also verify that identity while its own park is in progress.
func firstOperatorHome(rt *platformstate.FleetRegistryRecord, op platformstate.OperationRecord, in HandoffRequest, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord) (*operatorGuest, error) {
	a, h := target.Allocation, u.Home
	p := retirementObject(rt.VMInstance, "firstOperatorHome")
	deny := errors.New("first operator guest proof changed")
	if a == nil || a.Generation != 1 || a.ClaimedByUID != in.UID || a.EphemeralHomeGiB != nil ||
		!strings.HasPrefix(in.BuilderLease, "operator-") || a.LeaseID != in.BuilderLease || p["leaseId"] != in.BuilderLease ||
		op.ID != in.OperationID || p["operationId"] != op.ID || op.CreatedAt != target.CreatedAt || op.CreatedBy == nil || *op.CreatedBy != target.CreatedBy ||
		op.GatewayID == nil || *op.GatewayID != in.To || op.InputUID == nil || *op.InputUID != in.UID ||
		op.Input["awaitGuestRelease"] != nil || p["sourceGatewayId"] != in.From || in.Epoch < 0 || p["sourceEpoch"] != float64(in.Epoch) ||
		u.Fences.PendingNativeSchedulerRetirement != nil || h.Computer != nil || h.HomeArchive != nil || len(h.HomeErasure) != 0 ||
		h.HomeMigration != nil || h.HomeDisk["bootImage"] != nil {
		return nil, deny
	}
	g := &operatorGuest{instance: retirementText(p, "instanceId"), name: retirementText(rt.VM, "instanceName"), zone: retirementText(rt.VM, "zone"),
		boot: retirementText(p, "bootDiskId"), image: retirementText(p, "bootImageId"), disk: retirementText(p, "homeDiskId"), source: retirementText(p, "homeDiskSource")}
	if rt.GatewayID != in.To || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.Release != 1 || in.ToRelease != 1 ||
		rt.VMInstance["ownerUid"] != in.UID || rt.VMInstance["builderSlug"] != in.Slug || rt.VMInstance["gatewayId"] != in.To ||
		rt.VM["status"] != "RUNNING" || rt.VM["instanceId"] != g.instance || rt.VMStopOnPark != nil || rt.RetiredAt != nil ||
		rt.VMHome["durableRebuildCandidate"] != nil || rt.VMHome["durableRebuildRetiredHome"] != nil ||
		rt.VMHome["restoreCheckpoint"] != nil || rt.VMHome["returnOperationId"] != nil ||
		g.name == "" || g.zone == "" || g.source == "" || !instanceNumber.MatchString(g.instance) || !instanceNumber.MatchString(g.boot) ||
		!instanceNumber.MatchString(g.image) || !instanceNumber.MatchString(g.disk) || h.HomeDisk["id"] != g.disk || h.HomeDisk["source"] != g.source ||
		op.Status == "running" && (in.ClaimStartedAt < op.CreatedAt || op.Output["targetPodUid"] != compute.GatewayVMPodName(in.To, g.instance)) {
		return nil, deny
	}
	// A scheduled backup can finish after admission. It must be the
	// checkpoint this same VM just reported, never a restored home.
	if cp := h.HomeCheckpoint; cp != nil && (cp["instanceId"] != g.instance || retirementTime(cp, "completedAt") < target.CreatedAt ||
		!reflect.DeepEqual(cp, rt.VMHome["lastCheckpoint"])) {
		return nil, deny
	}
	return g, nil
}

func readOperatorGuest(ctx context.Context, tx *platformstate.Store, move platformstate.OperationRecord, in HandoffRequest, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord) (*operatorGuest, error) {
	warmID := "prepare-" + move.ID
	a := target.Allocation
	if move.Input["awaitGuestRelease"] != warmID || target.UpdatedBy != warmID || a == nil || a.Generation < 2 || a.EphemeralHomeGiB != nil ||
		!strings.HasPrefix(in.BuilderLease, "operator-") || a.LeaseID != in.BuilderLease || u.Fences.PendingNativeSchedulerRetirement != nil ||
		move.Input["sourceAssignmentEpoch"] != float64(in.Epoch) || move.CreatedBy == nil || *move.CreatedBy == "" {
		return nil, errOperatorGuest
	}
	warm, err := tx.Journal.GetOperation(ctx, warmID)
	if err != nil {
		return nil, err
	}
	if warm == nil || warm.Kind != "prewarm-gateway" || warm.Status != "succeeded" || warm.StartedAt == nil || warm.CompletedAt == nil ||
		warm.CreatedAt+1 != move.CreatedAt || warm.CreatedBy == nil || *warm.CreatedBy != *move.CreatedBy || warm.CancellationRequestedAt != nil || warm.SupersededBy != nil ||
		warm.GatewayID == nil || *warm.GatewayID != in.To || warm.InputUID == nil || *warm.InputUID != in.UID {
		return nil, errOperatorGuest
	}
	i, o := warm.Input, warm.Output
	verified := retirementTime(o, "guestVerifiedAt")
	if i["operatorMove"] != move.ID || i["mode"] != "guest-release" || i["uid"] != in.UID || i["gatewayId"] != in.To ||
		i["generation"] != float64(a.Generation) || i["leaseId"] != in.BuilderLease || i["fromGatewayId"] != in.From || o["sourceGatewayId"] != in.From ||
		i["sourceAssignmentEpoch"] != float64(in.Epoch) || o["sourceAssignmentEpoch"] != float64(in.Epoch) || o["release"] != float64(in.ToRelease) ||
		o["retainedVersion"] != "1" || o["prewarmState"] != "activation-ready" || verified < *warm.StartedAt || verified > *warm.CompletedAt ||
		move.StartedAt != nil && *move.StartedAt < *warm.CompletedAt {
		return nil, errOperatorGuest
	}
	rt, err := tx.FleetRegistry.Get(ctx, in.To)
	if err != nil {
		return nil, err
	}
	g := &operatorGuest{prior: retirementText(i, "operatorReturn"), instance: retirementText(i, "instanceId"), boot: retirementText(o, "bootDiskId"), image: retirementText(o, "bootImageId"), disk: retirementText(o, "homeDiskId"), source: retirementText(u.Home.HomeDisk, "source")}
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.Release != in.ToRelease || rt.VM["status"] != "RUNNING" || rt.VM["instanceId"] != g.instance ||
		rt.VMInstance["ownerUid"] != in.UID || rt.VMInstance["builderSlug"] != in.Slug || !instanceNumber.MatchString(g.instance) ||
		g.prior == "" || o["instanceId"] != g.instance || o["previousInstanceId"] != g.instance || !instanceNumber.MatchString(g.boot) ||
		!instanceNumber.MatchString(g.image) || !instanceNumber.MatchString(g.disk) || g.source == "" || u.Home.HomeDisk["id"] != g.disk {
		return nil, errOperatorGuest
	}
	g.name, g.zone = retirementText(rt.VM, "instanceName"), retirementText(rt.VM, "zone")
	prior, err := tx.Journal.GetOperation(ctx, g.prior)
	if err != nil {
		return nil, err
	}
	if g.name == "" || g.zone == "" || prior == nil || prior.Kind != "migrate-user" || prior.Status != "succeeded" || prior.CutoverCommittedAt == nil || prior.CompletedAt == nil ||
		*prior.CompletedAt > warm.CreatedAt || prior.Origin == nil || *prior.Origin != "operator" || prior.SchedulerHandoffReleased == nil ||
		!*prior.SchedulerHandoffReleased || prior.Input["fromGatewayId"] != in.To || prior.Input["uid"] != in.UID || prior.Input["userSlug"] != in.Slug ||
		prior.Output["returnInstance"] != g.instance || retirementObject(prior.Output, "nativeSourcePark")["parked"] != "suspended" ||
		prior.CancellationRequestedAt != nil || prior.SupersededBy != nil {
		return nil, errOperatorGuest
	}
	return g, nil
}

func (g operatorGuest) verify(ctx context.Context, vm compute.VmClient, in HandoffRequest, pod surge.SurgePod) error {
	v, ok := vm.(interface {
		VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error)
	})
	if !ok || pod.UID != compute.GatewayVMPodName(in.To, g.instance) || pod.PodIP == "" {
		return errOperatorGuest
	}
	guest, err := vm.Get(ctx, g.zone, g.name)
	if err != nil {
		return err
	}
	if guest == nil || guest.ID != g.instance || guest.Name != g.name || guest.Zone != g.zone || guest.Status != "RUNNING" || guest.InternalIP != pod.PodIP || guest.Metadata["gateway-id"] != in.To || guest.Metadata["octogee-owner-uid"] != in.UID {
		return errOperatorGuest
	}
	disks, err := v.VerifiedGuestDisks(ctx, *guest, in.UID, in.To)
	if err != nil {
		return err
	}
	if disks.BootDiskID != g.boot || disks.BootImageID != g.image || disks.Home["id"] != g.disk || disks.Home["source"] != g.source {
		return errOperatorGuest
	}
	return nil
}

// VerifyFirstOperatorDelivery checks the completed activation against the
// original blank-home receipt after deletion has detached the assignment.
// The caller separately verifies the deletion claim and exclusion of writers.
func VerifyFirstOperatorDelivery(ctx context.Context, tx *platformstate.Store, rt *platformstate.FleetRegistryRecord, target platformstate.GatewayRoot, u platformstate.PlatformUserRecord, disks compute.GuestDisks, deletion int64) error {
	p := retirementObject(rt.VMInstance, "firstOperatorHome")
	id, from := retirementText(p, "operationId"), retirementText(p, "sourceGatewayId")
	if id == "" || !strings.HasPrefix(from, "shared-") || target.BuilderSlug == nil || target.Allocation == nil || u.OpenClaw.ManagedBy != "operator" {
		return errOperatorGuest
	}
	moves, err := tx.Journal.ListOperationsForUID(ctx, u.UID, "migrate-user", nil)
	if err != nil {
		return err
	}
	var move *platformstate.OperationRecord
	for i := range moves {
		m := &moves[i]
		if m.ID == id {
			move = m
		} else if m.Input["toGatewayId"] == target.GatewayID || m.Input["fromGatewayId"] == target.GatewayID || m.GatewayID != nil && *m.GatewayID == target.GatewayID {
			return errOperatorGuest
		}
	}
	if move == nil || move.Status != "succeeded" || move.SupersededBy != nil || move.CancellationRequestedAt != nil || move.CancelledByDeletionID != nil ||
		move.RolledBack == nil || *move.RolledBack || move.StartedAt == nil || *move.StartedAt < retirementTime(rt.VM, "startedAt") ||
		move.CutoverCommittedAt == nil || *move.CutoverCommittedAt < *move.StartedAt || move.CompletedAt == nil || *move.CompletedAt < *move.CutoverCommittedAt || *move.CompletedAt > deletion ||
		move.SchedulerHandoffLost != nil || move.SchedulerHandoffReleased == nil || !*move.SchedulerHandoffReleased || move.SchedulerHandoffReleasedAt == nil || *move.SchedulerHandoffReleasedAt != *move.CompletedAt ||
		move.Input["source"] != "operator-isolated-gateway" || move.Input["uid"] != u.UID || move.Input["userSlug"] != *target.BuilderSlug ||
		move.Input["fromGatewayId"] != from || move.Input["toGatewayId"] != target.GatewayID || move.Output["sharedMoveVersion"] != "1" {
		return errOperatorGuest
	}
	in := HandoffRequest{OperationID: id, MigrationID: "mig-" + id, UID: u.UID, Slug: *target.BuilderSlug, From: from, To: target.GatewayID,
		BuilderLease: target.Allocation.LeaseID, ToRelease: target.DesiredRelease, ClaimStartedAt: *move.StartedAt, Epoch: int(retirementTime(p, "sourceEpoch"))}
	session := moveSession{MoveState: MoveState{Operation: *move, Request: in}}
	if !reflect.DeepEqual(move.SchedulerHandoff, session.handoff()) {
		return errOperatorGuest
	}
	g, err := firstOperatorHome(rt, *move, in, target, u)
	if err != nil || disks.BootDiskID != g.boot || disks.BootImageID != g.image || disks.Home["id"] != g.disk || disks.Home["source"] != g.source {
		return errOperatorGuest
	}
	if err := VerifyBuilderDelivery(ctx, tx, *move, in, compute.GatewayVMPodName(in.To, g.instance)); err != nil {
		return err
	}
	t, err := tx.ScheduleTransfers.Get(ctx, in.UID, in.MigrationID)
	if err != nil {
		return err
	}
	if t == nil || t.Slug != in.Slug || t.SourceGatewayID != from || t.TargetGatewayID != in.To || t.NativeExport != nil ||
		t.RestoredTo != in.To || t.RestoreAttemptedTo != in.To || t.RestoredAt != t.RestoreAttemptedAt || t.RestoredAt < *move.CutoverCommittedAt ||
		t.RestoredAt > *move.CompletedAt || t.RestoreFailures == nil || len(t.RestoreFailures) != 0 {
		return errOperatorGuest
	}
	return verifyIdleOperatorTransfers(ctx, tx, in)
}

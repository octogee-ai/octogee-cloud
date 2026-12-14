package migration

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

var errRetirement = errors.New("native scheduler retirement authority changed")

type retirementPlan struct {
	Receipt                                          retirementRecord
	Target, Instance, Name, Zone, HomeID, HomeSource string
	ImageID, ImageName, Project, ImageOperation      string
	Window                                           *compute.BootReplacementWindow
}

// A receipt is useful only when bound to the actual successful return.
func completedReturn(u platformstate.PlatformUserRecord, prior *platformstate.OperationRecord) bool {
	r := u.Fences.PendingNativeSchedulerRetirement
	for _, key := range []string{"uid", "slug", "sourceGatewayId", "sharedGatewayId", "returnOperationId", "migrationId", "homeDiskId", "homeDiskSource", "instanceName", "zone", "instanceId"} {
		if retirementText(r, key) == "" {
			return false
		}
	}
	cut, done := retirementTime(r, "cutoverCommittedAt"), retirementTime(r, "completedAt")
	if u.UID != r["uid"] || u.Slug == nil || *u.Slug != r["slug"] || cut == 0 || done < cut || prior == nil || prior.ID != r["returnOperationId"] || prior.Kind != "migrate-user" || prior.Status != "succeeded" || prior.CompletedAt == nil || *prior.CompletedAt < done || prior.CutoverCommittedAt == nil || *prior.CutoverCommittedAt != cut {
		return false
	}
	for _, v := range []retirementRecord{prior.Input, prior.SchedulerHandoff} {
		if v["uid"] != r["uid"] || v["fromGatewayId"] != r["sourceGatewayId"] || v["toGatewayId"] != r["sharedGatewayId"] {
			return false
		}
	}
	return prior.SchedulerHandoff["slug"] == r["slug"] && prior.SchedulerHandoff["migrationId"] == r["migrationId"]
}

func retirementProof(u platformstate.PlatformUserRecord, vm retirementRecord, target string, prior *platformstate.OperationRecord, ops []platformstate.OperationRecord, now int64) (*retirementPlan, error) {
	r, disk, a, l := u.Fences.PendingNativeSchedulerRetirement, u.Home.HomeDisk, u.Home.HomeArchive, u.ActivationLease
	p := &retirementPlan{Receipt: r, Target: target, Instance: retirementText(vm, "instanceId"), Name: retirementText(vm, "instanceName"), Zone: retirementText(vm, "zone"), HomeID: retirementText(disk, "id"), HomeSource: retirementText(disk, "source")}
	if !completedReturn(u, prior) || !instanceNumber.MatchString(p.Instance) || p.Name == "" || p.Zone == "" || p.HomeID == "" || p.HomeSource == "" || target == "" {
		return nil, errRetirement
	}
	if p.HomeID != r["homeDiskId"] || p.HomeSource != r["homeDiskSource"] {
		restored, snap := retirementObject(a, "restoredDisk"), retirementObject(a, "snapshot")
		if a["phase"] != "restored" || a["gatewayId"] != r["sourceGatewayId"] || !reflect.DeepEqual(a["nativeSchedulerRetirement"], r) || a["targetGatewayId"] != target || a["restoredInstanceId"] != p.Instance || l["targetGatewayId"] != target || retirementText(l, "leaseId") == "" || l["leaseId"] != a["leaseId"] || retirementTime(l, "generation") == 0 || retirementTime(l, "generation") != retirementTime(a, "generation") ||
			snap["sourceDiskId"] != r["homeDiskId"] || snap["sourceDisk"] != r["homeDiskSource"] || restored["zone"] != p.Zone || restored["id"] != p.HomeID || restored["source"] != p.HomeSource {
			return nil, errRetirement
		}
		return p, nil
	}
	if p.Name != r["instanceName"] || p.Zone != r["zone"] {
		return nil, errRetirement
	}
	if p.Instance == r["instanceId"] {
		return p, nil
	}
	image := retirementObject(disk, "bootImage")
	prev := retirementObject(image, "sourceComputer")
	p.ImageID, p.ImageName, p.Project, p.ImageOperation = retirementText(image, "id"), retirementText(image, "name"), retirementText(image, "project"), retirementText(image, "operationId")
	if !instanceNumber.MatchString(p.ImageID) || p.ImageName == "" || p.Project == "" || p.ImageOperation == "" || image["homeAdmission"] != true || image["homeId"] != r["homeDiskId"] || prev["name"] != p.Name || prev["zone"] != p.Zone || prev["gatewayId"] != r["sourceGatewayId"] && prev["gatewayId"] != target || !instanceNumber.MatchString(retirementText(prev, "instanceId")) {
		return nil, errRetirement
	}
	hasReceipt := false
	for _, key := range []string{"nativeSchedulerRetirement", "legacySchedulerRetirement"} {
		if explicit, ok := image[key]; ok {
			if !reflect.DeepEqual(explicit, r) {
				return nil, errRetirement
			}
			hasReceipt = true
		}
	}
	if hasReceipt || prev["instanceId"] == r["instanceId"] {
		return p, nil
	}
	if prev["gatewayId"] != r["sourceGatewayId"] {
		return nil, errRetirement
	}
	var err error
	p.Window, err = historicalBoot(r, image, p.Instance, prior, ops, now)
	return p, err
}

type retirementVM interface {
	VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error)
	VerifyBootReplacement(context.Context, compute.BootReplacementWindow) (bool, error)
}

func (p *retirementPlan) verify(ctx context.Context, vm compute.VmClient, pod surge.SurgePod) error {
	v, ok := vm.(retirementVM)
	if !ok || pod.UID != compute.GatewayVMPodName(p.Target, p.Instance) || pod.PodIP == "" {
		return errRetirement
	}
	guest, err := vm.Get(ctx, p.Zone, p.Name)
	if err != nil {
		return err
	}
	uid := retirementText(p.Receipt, "uid")
	if guest == nil || guest.ID != p.Instance || guest.Name != p.Name || guest.Zone != p.Zone || guest.Status != "RUNNING" || guest.InternalIP != pod.PodIP || guest.Metadata["gateway-id"] != p.Target || guest.Metadata["octogee-owner-uid"] != uid {
		return errRetirement
	}
	disks, err := v.VerifiedGuestDisks(ctx, *guest, uid, p.Target)
	if err != nil {
		return err
	}
	return p.verifyStorage(ctx, vm, disks)
}
func (p *retirementPlan) verifyStorage(ctx context.Context, vm compute.VmClient, disks compute.GuestDisks) error {
	if p.Window != nil {
		v, ok := vm.(retirementVM)
		if !ok {
			return errRetirement
		}
		ok, err := v.VerifyBootReplacement(ctx, *p.Window)
		if err != nil {
			return err
		}
		if !ok {
			return errRetirement
		}
	}
	if disks.Home["id"] != p.HomeID || disks.Home["source"] != p.HomeSource {
		return errRetirement
	}
	if p.ImageID != "" {
		if disks.BootImageID != p.ImageID || disks.BootImageName != p.ImageName {
			return errRetirement
		}
		image, err := vm.ReadImage(ctx, p.Project, p.ImageName)
		if err != nil {
			return err
		}
		if image == nil || image.ID != p.ImageID || image.Image != p.ImageName || image.Status != "READY" || !image.HomeAdmission {
			return errRetirement
		}
	}
	return nil
}
func (p *retirementPlan) retire(ctx context.Context, vm compute.VmClient, pod surge.SurgePod, check func(context.Context) error, call func(context.Context, surge.SchedulerMigrationReq) (*surge.SchedulerMigrationResult, error)) error {
	if err := p.verify(ctx, vm, pod); err != nil {
		return err
	}
	if err := check(ctx); err != nil {
		return err
	}
	id := retirementText(p.Receipt, "migrationId")
	ack, err := call(ctx, surge.SchedulerMigrationReq{OperationID: id, Slug: retirementText(p.Receipt, "slug"), GatewayID: p.Target, Pod: pod, Phase: "retire"})
	if err != nil {
		return err
	}
	if ack == nil || ack.OperationID != id || ack.Phase != "retire" || !ack.Drained || ack.AgentIDs == nil {
		return errors.New("prior scheduler retirement was not acknowledged")
	}
	return p.verify(ctx, vm, pod)
}

// Check the retained VM before admitting a Builder move. Repeated reads during
// migration must reproduce exactly this proof, including the old handoff ID.
func ReadSchedulerRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, target string, now int64) (*retirementPlan, error) {
	r := u.Fences.PendingNativeSchedulerRetirement
	if r == nil {
		return nil, nil
	}
	rt, err := tx.FleetRegistry.Get(ctx, target)
	if err != nil {
		return nil, err
	}
	if rt == nil || rt.Runtime == nil || *rt.Runtime != "gce-vm" || rt.VM["status"] != "RUNNING" || rt.VMInstance["ownerUid"] != u.UID || u.Slug == nil || rt.VMInstance["builderSlug"] != *u.Slug || retirementTime(rt.VMInstance, "replicas") != 1 || rt.VMStopOnPark != nil {
		return nil, errRetirement
	}
	return readRetirementHistory(ctx, tx, u, rt.VM, target, now)
}

func readRetirementHistory(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, vm retirementRecord, target string, now int64) (*retirementPlan, error) {
	r := u.Fences.PendingNativeSchedulerRetirement
	prior, err := tx.Journal.GetOperation(ctx, retirementText(r, "returnOperationId"))
	if err != nil {
		return nil, err
	}
	var ops []platformstate.OperationRecord
	if vm["instanceId"] != r["instanceId"] && u.Home.HomeDisk["id"] == r["homeDiskId"] {
		ops, err = tx.Journal.ListOperationsForUID(ctx, u.UID, "prewarm-gateway", []string{"succeeded"})
		if err != nil {
			return nil, err
		}
	}
	return retirementProof(u, vm, target, prior, ops, now)
}

func (p *retirementPlan) digest() string {
	b, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func checkedRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, op platformstate.OperationRecord, in HandoffRequest) (*retirementPlan, error) {
	if in.BuilderLease == "" {
		return nil, nil
	}
	p, err := ReadSchedulerRetirement(ctx, tx, u, in.To, time.Now().UnixMilli())
	if err != nil {
		return nil, err
	}
	if op.Status == "running" {
		pin := op.Output["priorSchedulerDigest"]
		if p == nil && pin != nil || p != nil && pin != p.digest() {
			return nil, errRetirement
		}
	}
	return p, nil
}

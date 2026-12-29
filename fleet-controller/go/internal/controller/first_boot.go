package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/vmhealth"
)

type diskVerifier interface {
	VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error)
}

var imageName = regexp.MustCompile(`^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$`)
var vmSegment = regexp.MustCompile(`[^a-z0-9]+`)

func rebuiltComputerName(environment, uid, id string) string {
	return computerName(environment, "rebuild-"+helm.CanonicalFingerprint([]string{uid, id})[:24])
}

func computerName(environment, uid string) string {
	uid = strings.TrimSpace(uid)
	prefix := "octogee-computer-" + environment + "-"
	normalized := strings.Trim(vmSegment.ReplaceAllString(strings.ToLower(uid), "-"), "-")
	if normalized == "" {
		return ""
	}
	if len(prefix)+len(normalized) <= 63 {
		return prefix + normalized
	}
	hash := uint32(2166136261)
	for _, code := range utf16.Encode([]rune(uid)) {
		hash = (hash ^ uint32(code)) * 16777619
	}
	return fmt.Sprintf("%s%s-%08x", prefix, strings.TrimRight(normalized[:63-len(prefix)-9], "-"), hash)
}

func freshTarget(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, now int64) (*platformstate.PlatformUserRecord, error) {
	id, uid := root.GatewayID, value(root.OwnerUID)
	refuse := errors.New("first boot requires a new isolated allocation with an authoritative shared source")
	if rt != nil && rt.VMHome["durableRebuildCandidate"] != nil {
		if root.LiveRelease != nil || rt.Lifecycle != "provisioning" || rt.VM != nil || rt.VMSpec == nil {
			return nil, refuse
		}
		prior, revision, err := tx.Gateways.GetVMRuntime(ctx, id)
		if err != nil {
			return nil, err
		}
		if prior != nil || revision != "" {
			return nil, refuse
		}
		owner, err := adminapi.RebuildCandidateOwner(ctx, tx, root, rt, now)
		if err != nil {
			return nil, err
		}
		owner.Home = platformstate.UserHomeState{}
		return owner, nil
	}
	reusing := rt != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease
	upgradingArchived := rt != nil && root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving"
	if rt == nil || rt.GatewayID != id || value(rt.Runtime) != "gce-vm" || !reusing && !upgradingArchived && (rt.Lifecycle != "provisioning" || rt.Release != 0 || root.LiveRelease != nil || root.DesiredRelease != 1) || rt.VM != nil || rt.VMInstance != nil || rt.VMHome != nil || rt.VMStopOnPark != nil || vmhealth.BootRecoveryBlocked(rt) || rt.VMSpec == nil || uid == "" || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil {
		return nil, refuse
	}
	a := root.Allocation
	if a == nil || a.Generation < 1 || a.ClaimedByUID != uid || a.LeaseID == "" || a.EphemeralHomeGiB != nil {
		return nil, refuse
	}
	user, err := tx.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	if checkVMStorage(root, user) != nil || user.Gateway == nil || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		return nil, refuse
	}
	if reusing || upgradingArchived {
		if err := verifiedDisposal(ctx, tx, root, user); err != nil {
			return nil, err
		}
	}
	if user.Gateway.GatewayID == id {
		if !reusing || !leaseCurrent(root, user) || user.Home.HomeArchive != nil || len(user.Home.HomeErasure) > 0 {
			return nil, refuse
		}
		assigned, err := tx.Gateways.GetAssignment(ctx, id, uid)
		if err != nil {
			return nil, err
		}
		if assigned == nil || assigned.State != "serving" || assigned.Slug != value(user.Slug) {
			return nil, refuse
		}
		return user, nil
	}
	h, f := user.Home, user.Fences
	if upgradingArchived && (h.HomeArchive == nil || !storedRestoreTarget(root, rt, user)) {
		return nil, refuse
	}
	retained := h.HomeDisk != nil
	if retained && (h.HomeMigration == nil || h.HomeDisk["id"] == nil || h.HomeDisk["source"] == nil) {
		return nil, refuse
	}
	if h.HomeMigration != nil {
		prepared, _ := h.HomeMigration["preparedFor"].(map[string]any)
		if h.HomeMigration["phase"] != "complete" || !retained && (h.HomeMigration["target"] != nil || h.HomeMigration["source"] != nil) || prepared["leaseId"] != a.LeaseID || number(prepared["generation"]) != int64(a.Generation) || prepared["sizingKey"] != value(root.SizingProfile) {
			return nil, refuse
		}
	}
	if h.Computer != nil {
		if reusing || upgradingArchived || !user.Admitted || !retained || a.Kind != "disposable-builder" || h.HomeArchive != nil && h.HomeArchive["phase"] != "restored" {
			return nil, refuse
		}
		if err := detachedDemand(ctx, tx, root, user); err != nil {
			return nil, err
		}
	}
	stale, err := adminapi.ReplacedHomeBackup(ctx, tx, user)
	if err != nil {
		return nil, err
	}
	if h.Computer == nil && (h.HomeArchive != nil || h.HomeCheckpoint != nil && !stale) && !storedRestoreTarget(root, rt, user) || len(h.HomeErasure) > 0 || !retained && h.ProjectStorageNativeBoot != nil && *h.ProjectStorageNativeBoot || f.ComputerRecovery != nil || f.RestoreFence != nil || f.Migration != nil || f.RuntimeResetPending() {
		return nil, refuse
	}
	prior, revision, err := tx.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return nil, err
	}
	if !reusing && !upgradingArchived && (prior != nil || revision != "") {
		return nil, refuse
	}
	return user, firstSource(ctx, tx, root, user)
}

func firstSource(ctx context.Context, tx *platformstate.Store, root platformstate.GatewayRoot, user *platformstate.PlatformUserRecord) error {
	refuse := errors.New("first boot source assignment or activation changed")
	id, uid, a := root.GatewayID, value(root.OwnerUID), root.Allocation
	if user == nil || user.Gateway == nil || a == nil || a.ClaimedByUID != uid || user.UID != uid || user.Gateway.GatewayID == id || user.AccountLifecycle != nil && user.AccountLifecycle.Status != "active" {
		return refuse
	}
	source := user.Gateway.GatewayID
	shared, err := tx.Gateways.GetRoot(ctx, source)
	if err != nil {
		return err
	}
	assigned, err := tx.Gateways.GetAssignment(ctx, source, uid)
	if err != nil {
		return err
	}
	if shared == nil || shared.GatewayClass != "shared" || shared.RetirementClaim != nil || shared.DesiredStatus == "retired" || assigned == nil || assigned.State != "serving" || assigned.Slug != value(user.Slug) {
		return refuse
	}
	if strings.HasPrefix(a.LeaseID, "operator-") && user.OpenClaw.ManagedBy == "operator" {
		ops, err := tx.Journal.ListOperationsForUID(ctx, uid, "migrate-user", []string{"pending", "running"})
		if err != nil {
			return err
		}
		if len(ops) == 1 && ops[0].CancellationRequestedAt == nil && ops[0].Input["source"] == "operator-isolated-gateway" && ops[0].Input["fromGatewayId"] == source && ops[0].Input["toGatewayId"] == id && ops[0].Input["uid"] == uid {
			// The detached pointer is cleared at VM publication. Check the
			// prepared move again before admitting that guest's first boot.
			proof := nestedMap(user.Home.HomeMigration, "preparedFor")
			if root.LiveRelease == nil && proof["leaseId"] == a.LeaseID && proof["operatorMoveId"] != nil &&
				(!originalMoveTarget(&root, ops[0]) || !preparedOperatorRebind(user.Home.HomeMigration, ops[0].ID, source, assigned.Epoch)) {
				return refuse
			}
			return nil
		}
		return refuse
	}
	l := user.ActivationLease
	if l["leaseId"] != a.LeaseID || number(l["generation"]) != int64(a.Generation) || l["targetGatewayId"] != id || l["status"] != "provisioning" || l["sourceGatewayId"] != source || l["sourceAssignmentEpoch"] == nil || number(l["sourceAssignmentEpoch"]) != int64(assigned.Epoch) {
		return refuse
	}
	return nil
}

var imageProject = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func freshBuilderPin(raw, project, gateway, edge string) (map[string]string, error) {
	if raw == "" {
		return nil, nil
	}
	var pin map[string]string
	if json.Unmarshal([]byte(raw), &pin) != nil || len(pin) != 5 || !imageProject.MatchString(pin["project"]) || !imageName.MatchString(pin["name"]) || !guestID.MatchString(pin["id"]) || !digestPattern.MatchString(pin["gatewayDigest"]) || !digestPattern.MatchString(pin["edgeDigest"]) {
		return nil, errors.New("invalid fresh Builder image configuration")
	}
	if _, err := strconv.ParseUint(pin["id"], 10, 64); err != nil {
		return nil, errors.New("invalid fresh Builder image ID")
	}
	if pin["project"] != project {
		return nil, errors.New("fresh Builder image project mismatch")
	}
	if !strings.HasSuffix(gateway, "@"+pin["gatewayDigest"]) || !strings.HasSuffix(edge, "@"+pin["edgeDigest"]) {
		return nil, errors.New("fresh Builder image does not match the requested gateway and edge release")
	}
	return pin, nil
}

// Helm can install a pin before Shared has rolled. Check the actual proposed
// release before allocating a root, not the controller's bootstrap defaults.
// This runs inside the placement transaction and must not contact Compute.
func (d *deploymentReconciler) checkFreshBuilderRelease(payload map[string]any) error {
	raw := d.env["OCTOGEE_FRESH_BUILDER_IMAGE"]
	if raw == "" {
		return nil
	}
	var spec map[string]any
	if json.Unmarshal([]byte(d.env["GATEWAY_VM_SPEC_JSON"]), &spec) != nil || spec == nil {
		return errors.New("fresh Builder VM specification unavailable")
	}
	gateway, edge := adminapi.GuestImageRefs(payload)
	_, err := freshBuilderPin(raw, valueOr(textField(spec, "imageProject"), d.env["GATEWAY_COMPUTE_PROJECT_ID"]), gateway, edge)
	return err
}

func (d *deploymentReconciler) firstImage(ctx context.Context, spec map[string]any, opts helm.UpsertInstanceOpts, fresh bool) (*compute.BootImageConfig, error) {
	project := valueOr(textField(spec, "imageProject"), d.env["GATEWAY_COMPUTE_PROJECT_ID"])
	if project == "" || textField(spec, "imageFamily") == "" {
		return nil, errors.New("VM image project or family unavailable")
	}
	pin, err := freshBuilderPin(d.env["OCTOGEE_FRESH_BUILDER_IMAGE"], project, opts.ImageTag, opts.GatewayEdgeImageTag)
	if err != nil && fresh {
		return nil, err
	}
	if pin != nil {
		image, err := d.vm.ReadImage(ctx, project, pin["name"])
		if err != nil {
			return nil, err
		}
		if image != nil && image.Project == project && image.ID == pin["id"] && image.Image == pin["name"] && image.Status == "READY" && !image.Deprecated {
			return image, nil
		}
		if fresh {
			return nil, errors.New("configured fresh Builder image is missing, changed, deprecated or not ready")
		}
	}
	// Only unpinned fresh allocations and legacy recovery paths may use the family.
	image, err := d.vm.ReadFamilyImage(ctx, project, textField(spec, "imageFamily"))
	if err != nil {
		return nil, err
	}
	if image == nil || !imageName.MatchString(image.Image) || image.Status != "READY" || !numericID.MatchString(image.ID) {
		return nil, errors.New("VM image family unavailable")
	}
	return image, nil
}

type retainedHomeVerifier interface {
	VerifyDetachedOwnerHome(context.Context, map[string]any, string) error
}

func (d *deploymentReconciler) bootForHome(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord, opts helm.UpsertInstanceOpts) (*compute.BootImageConfig, error) {
	disk := u.Home.HomeDisk
	if u.Home.HomeArchive != nil {
		return d.prepareArchivedHome(ctx, root, rt, u, opts)
	}
	if disk == nil {
		fresh := root.ImageProfile != "standard" && rt.VMHome["durableRebuildCandidate"] == nil && rt.VMHome["restoreCheckpoint"] == nil && u.Home.HomeCheckpoint == nil
		return d.firstImage(ctx, rt.VMSpec, opts, fresh)
	}
	project := valueOr(textField(rt.VMSpec, "imageProject"), d.env["GATEWAY_COMPUTE_PROJECT_ID"])
	pin, _ := disk["bootImage"].(map[string]any)
	if disk["bootImage"] == nil {
		verifier, ok := d.vm.(retainedHomeVerifier)
		if !ok {
			return nil, errors.New("retained disk confirmation unavailable")
		}
		if err := verifier.VerifyDetachedOwnerHome(ctx, disk, u.UID); err != nil {
			return nil, err
		}
		candidate, err := d.vm.ReadFamilyImage(ctx, project, textField(rt.VMSpec, "imageFamily"))
		if err != nil {
			return nil, err
		}
		if candidate == nil || candidate.Status != "READY" || candidate.Deprecated || !candidate.HomeAdmission || !numericID.MatchString(candidate.ID) || !imageName.MatchString(candidate.Image) {
			return nil, errors.New("image family cannot admit retained storage")
		}
		pin = map[string]any{"project": project, "name": candidate.Image, "id": candidate.ID, "homeId": disk["id"], "previous": nil, "operationId": nil, "sourceComputer": nil, "homeAdmission": true}
		updated := maps.Clone(disk)
		updated["bootImage"] = pin
		err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "retained-boot-image.select"}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, root.GatewayID)
			if err != nil {
				return err
			}
			status, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || status == nil || !reflect.DeepEqual(status.VMSpec, rt.VMSpec) || !reflect.DeepEqual(status.VMHome, rt.VMHome) {
				return errors.New("retained VM allocation changed during selection")
			}
			owner, err := freshTarget(ctx, tx, *current, status, d.now().UnixMilli())
			if err != nil {
				return err
			}
			if owner.Revision != u.Revision || !reflect.DeepEqual(owner.Home.HomeDisk, disk) {
				return errors.New("retained disk anchor changed")
			}
			return tx.Users.Patch(ctx, u.UID, map[string]any{"home": map[string]any{"homeDisk": updated}}, &platformstate.UserFence{Revision: u.Revision})
		})
		if err != nil {
			return nil, err
		}
		refreshed, err := d.store.Users.Get(ctx, u.UID)
		if err != nil {
			return nil, err
		}
		if refreshed == nil || !reflect.DeepEqual(refreshed.Home.HomeDisk, updated) {
			return nil, errors.New("retained boot selection changed")
		}
		*u = *refreshed
	}
	if !imageName.MatchString(textField(pin, "project")) || !imageName.MatchString(textField(pin, "name")) || !numericID.MatchString(textField(pin, "id")) || pin["homeId"] != disk["id"] {
		return nil, errors.New("invalid retained image anchor")
	}
	image, err := d.vm.ReadImage(ctx, textField(pin, "project"), textField(pin, "name"))
	if err != nil {
		return nil, err
	}
	if image == nil || !image.HomeAdmission || image.Image != pin["name"] || image.ID != pin["id"] || image.Status != "READY" {
		return nil, errors.New("pinned boot image changed or cannot admit retained storage")
	}
	return image, nil
}

func (d *deploymentReconciler) createFirstVM(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, opts helm.UpsertInstanceOpts, bridge string, user *platformstate.PlatformUserRecord, image *compute.BootImageConfig, check func() error) (*compute.VmDescription, compute.GuestDisks, error) {
	var empty compute.GuestDisks
	verifier, ok := d.vm.(diskVerifier)
	if !ok {
		return nil, empty, errors.New("verified guest disks required")
	}
	id, uid := root.GatewayID, *root.OwnerUID
	environment := d.releaseEnvironment
	if environment != "test" && environment != "prod" {
		return nil, empty, errors.New("unknown compute environment")
	}
	name := computerName(environment, uid)
	candidate := rt.VMHome["durableRebuildCandidate"] != nil
	if candidate {
		if user.Home.HomeDisk != nil {
			return nil, empty, errors.New("candidate cannot attach an existing home")
		}
		name = rebuiltComputerName(environment, uid, id)
	}
	spec := rt.VMSpec
	zonesRaw, _ := spec["zones"].([]any)
	zones := make([]string, 0, len(zonesRaw))
	for _, raw := range zonesRaw {
		z, _ := raw.(string)
		if z == "" || slices.Contains(zones, z) {
			return nil, empty, errors.New("invalid VM zones")
		}
		zones = append(zones, z)
	}
	if name == "" || len(zones) == 0 || net.ParseIP(bridge) == nil || textField(spec, "serviceAccountEmail") == "" || textField(spec, "subnetwork") == "" || textField(spec, "desktop") == "" || number(spec["homeDiskSizeGb"]) < 10 || textField(spec, "bootDiskType") == "" || d.env["GATEWAY_COMPUTE_PROJECT_ID"] == "" {
		return nil, empty, errors.New("incomplete first boot identity")
	}
	labels := map[string]string{"octogee-environment": environment, "octogee-owner-uid": strings.ToLower(uid), "purpose": "octogee-computer"}
	metadata := map[string]string{"gateway-id": id, "octogee-owner-uid": uid, "octogee-environment": environment, "gateway-image": opts.ImageRepository + ":" + opts.ImageTag, "octogee-api-url": "http://" + bridge + ":3001", "octogee-computer-desktop": textField(spec, "desktop")}
	if candidate {
		labels["purpose"] = "octogee-rebuild-candidate"
		labels["octogee-gateway-id"] = strings.ToLower(id)
	}
	found, err := d.vm.List(ctx, "", maps.Clone(labels))
	if err != nil {
		return nil, empty, err
	}
	if len(found) > 1 {
		return nil, empty, errors.New("duplicate VM inventory for owner")
	}
	labels["octogee-gateway-id"] = strings.ToLower(id)
	account := textField(spec, "serviceAccountEmail")
	var vm *compute.VmDescription
	home := user.Home.HomeDisk
	if home != nil {
		zone := textField(home, "zone")
		if !slices.Contains(zones, zone) {
			return nil, empty, errors.New("retained disk outside configured zones")
		}
		zones = []string{zone}
	}
	bootID := image.ID

	if len(found) == 1 {
		vm = &found[0]
		created, err := time.Parse(time.RFC3339Nano, vm.CreationTimestamp)
		if err != nil || created.UnixMilli() < root.CreatedAt {
			return nil, empty, errors.New("existing VM predates allocation")
		}
	} else {
		request := compute.VmCreateOpts{Name: name, MachineType: textField(spec, "machineType"), ProvisioningModel: compute.ProvisioningModel(textField(spec, "provisioningModel")), BootImage: "projects/" + image.Project + "/global/images/" + image.Image, BootDiskType: textField(spec, "bootDiskType"), BootDiskSizeGiB: int(number(spec["diskSizeGb"])), HomeDiskSizeGiB: int(number(spec["homeDiskSizeGb"])), Subnetwork: textField(spec, "subnetwork"), ServiceAccount: account, Tags: []string{"octogee-computer"}, Labels: labels, Metadata: metadata}
		if home != nil {
			verifier, ok := d.vm.(retainedHomeVerifier)
			if !ok {
				return nil, empty, errors.New("retained disk confirmation unavailable")
			}
			if err := verifier.VerifyDetachedOwnerHome(ctx, home, uid); err != nil {
				return nil, empty, err
			}
			request.HomeDiskSource = textField(home, "source")
			request.HomeDiskSizeGiB = 0
		}
		if err := check(); err != nil {
			return nil, empty, err
		}
		vm, err = d.vm.PlaceAcrossZones(ctx, zones, request, false)
		if err != nil {
			return nil, empty, err
		}
	}
	if vm == nil || vm.Name != name || !slices.Contains(zones, vm.Zone) || !numericID.MatchString(vm.ID) || vm.Status != "RUNNING" || net.ParseIP(vm.InternalIP) == nil || vm.ExternalIP != "" || vm.MachineType != spec["machineType"] || string(vm.ProvisioningModel) != spec["provisioningModel"] || !vm.HasIdentity(account) {
		return nil, empty, errors.New("VM placement requires a running owned instance")
	}
	for _, pair := range [][2]map[string]string{{labels, vm.Labels}, {metadata, vm.Metadata}} {
		for key, v := range pair[0] {
			if v == "" || pair[1][key] != v {
				return nil, empty, errors.New("VM belongs to another allocation")
			}
		}
	}
	disks, err := verifier.VerifiedGuestDisks(ctx, *vm, uid, id)
	if err != nil {
		return nil, empty, err
	}
	if home != nil && (disks.Home["id"] != home["id"] || disks.Home["source"] != home["source"]) {
		return nil, empty, errors.New("retained disk attachment changed")
	}
	if disks.BootImageID != bootID || home == nil && disks.Home["name"] != name+"-home" || number(disks.Home["sizeGb"]) < number(spec["homeDiskSizeGb"]) {
		return nil, empty, errors.New("guest disk identity changed during placement")
	}
	return vm, disks, nil
}

func vmState(vm compute.VmDescription, started, now int64) map[string]any {
	return map[string]any{"instanceName": vm.Name, "zone": vm.Zone, "instanceId": vm.ID, "internalIp": vm.InternalIP, "status": vm.Status, "startedAt": started, "provisioningModel": vm.ProvisioningModel, "updatedAt": now, "stopReason": nil}
}

func firstOperatorReceipt(root platformstate.GatewayRoot, move, source string, epoch int, instance string, disks compute.GuestDisks) map[string]any {
	return map[string]any{
		"operationId": move, "leaseId": root.Allocation.LeaseID, "sourceGatewayId": source,
		"sourceEpoch": float64(epoch), "instanceId": instance, "bootDiskId": disks.BootDiskID, "bootImageId": disks.BootImageID,
		"homeDiskId": disks.Home["id"], "homeDiskSource": disks.Home["source"],
	}
}

func (d *deploymentReconciler) firstBoot(ctx context.Context, root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord) error {
	if d.vm == nil || d.beforeWrite == nil || d.chartFP == "" || d.chartFP == "unknown" {
		return errors.New("VM provisioning unavailable")
	}
	if err := d.prepareOperatorHome(ctx, root, rt); err != nil {
		return err
	}
	user, err := freshTarget(ctx, d.store, root, rt, d.now().UnixMilli())
	if err != nil {
		return err
	}
	lineage, err := parkedLineage(ctx, d.store, root, user, d.now().UnixMilli())
	if err != nil {
		return err
	}
	rel, err := d.store.Gateways.GetRelease(ctx, root.GatewayID, root.DesiredRelease)
	if err != nil {
		return err
	}
	opts, _, err := d.vmReleaseOptions(ctx, root, rt, rel)
	if err != nil {
		return err
	}
	var image *compute.BootImageConfig
	if user.Home.Computer == nil {
		image, err = d.bootForHome(ctx, root, rt, user, opts)
		if err != nil {
			return err
		}
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	if err := d.beforeWrite(ctx, root); err != nil {
		return err
	}
	if opts.OpenShell != nil && image != nil {
		if err := d.checkOpenShellDesktop(image.Image); err != nil {
			return err
		}
	}
	bundle, err := d.renderVMRelease(ctx, root, rt, user, opts, bridge, nil)
	if err != nil {
		return err
	}
	if err := verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
		return err
	}
	id := root.GatewayID
	var vm *compute.VmDescription
	var disks compute.GuestDisks
	publish := func() error {
		return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.first-boot", ReadOnly: vm == nil}, func(tx *platformstate.Store) error {
			current, err := tx.Gateways.GetRoot(ctx, id)
			if err != nil {
				return err
			}
			status, err := tx.FleetRegistry.Get(ctx, id)
			if err != nil {
				return err
			}
			if current == nil || current.Revision != root.Revision || status == nil || !reflect.DeepEqual(status.VMSpec, rt.VMSpec) || !reflect.DeepEqual(status.VMHome, rt.VMHome) {
				return errors.New("VM allocation changed")
			}
			owner, err := freshTarget(ctx, tx, *current, status, d.now().UnixMilli())
			if err != nil {
				return err
			}
			if owner.Revision != user.Revision {
				return errors.New("VM owner changed during first boot")
			}
			currentLineage, err := parkedLineage(ctx, tx, *current, owner, d.now().UnixMilli())
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(currentLineage, lineage) {
				return errComputerChanged
			}
			live, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
			if err != nil {
				return err
			}
			if live == nil || live.PayloadHash != rel.PayloadHash {
				return errors.New("VM release changed during first boot")
			}
			if vm == nil {
				return nil
			}
			if bundle["openshell"] != nil {
				if err := d.checkOpenShellDesktop(disks.BootImageName); err != nil {
					return err
				}
			}
			started, err := time.Parse(time.RFC3339Nano, vm.LastStartTimestamp)
			if err != nil {
				return errors.New("VM start time unavailable")
			}
			state := vmState(*vm, started.UnixMilli(), d.now().UnixMilli())
			anchored := map[string]any{}
			if owner.Home.HomeArchive == nil || owner.Home.Computer != nil {
				maps.Copy(anchored, owner.Home.HomeDisk)
			}
			maps.Copy(anchored, disks.Home)
			home := map[string]any{"homeDisk": anchored}
			if owner.Home.Computer != nil {
				if !recordedComputer(*vm, owner, d.releaseEnvironment) || vm.Metadata["gateway-id"] != id || anchored["id"] != owner.Home.HomeDisk["id"] || anchored["source"] != owner.Home.HomeDisk["source"] {
					return errComputerChanged
				}
				home["computer"] = platformstate.Clear
				if owner.Home.HomeArchive != nil {
					rearmed, e := adminapi.DetachedArchive(ctx, tx, owner)
					if e != nil {
						return e
					}
					home["homeArchive"] = rearmed
				}
			} else if a := owner.Home.HomeArchive; a != nil {
				restored, e := restoredArchive(a, vm, anchored)
				if e != nil {
					return e
				}
				home["homeArchive"] = restored
				home["homeCheckpoint"] = platformstate.Clear
			} else if owner.Gateway != nil && owner.Gateway.GatewayID != id {
				stale, e := adminapi.ReplacedHomeBackup(ctx, tx, owner)
				if e != nil {
					return e
				}
				if stale {
					home["homeCheckpoint"] = platformstate.Clear
				}
			}
			volumes, _ := bundle["volumes"].([]any)
			for _, item := range volumes {
				v, _ := item.(map[string]any)
				if v["name"] == "project-materializations" && v["kind"] == "ephemeral" {
					home["projectStorageNativeBoot"] = true
				}
			}
			instance := deploymentInstance(opts, root)
			patch := map[string]any{"vmInstance": instance, "vm": state}
			// Only this transaction can attest that the operator move
			// provisioned this computer, on a new disk or on the disk that a
			// replacement kept, before persisting it as the owner's home.
			if h := owner.Home; root.LiveRelease == nil && root.Allocation != nil && root.Allocation.Generation == 1 &&
				strings.HasPrefix(root.Allocation.LeaseID, "operator-") && h.Computer == nil && h.HomeArchive == nil &&
				owner.Fences.PendingNativeSchedulerRetirement == nil && status.VMHome == nil {
				previous := nestedMap(nestedMap(h.HomeDisk, "bootImage"), "sourceComputer")
				attested := h.HomeDisk == nil && h.HomeMigration == nil && h.HomeCheckpoint == nil
				if !attested {
					if attested, err = adminapi.ReplacedComputer(ctx, tx, textField(previous, "gatewayId"), owner); err != nil {
						return err
					}
				}
				if attested {
					move, epoch, err := operatorRebindMove(ctx, tx, root, owner)
					if err != nil {
						return err
					}
					receipt := firstOperatorReceipt(root, move, owner.Gateway.GatewayID, epoch, vm.ID, disks)
					if h.HomeDisk != nil {
						receipt["replacedInstanceId"] = textField(previous, "instanceId")
					}
					instance["firstOperatorHome"] = receipt
				}
			}
			if candidate := nestedMap(status.VMHome, "durableRebuildCandidate"); candidate != nil {
				original, err := tx.Users.Get(ctx, owner.UID)
				if err != nil {
					return err
				}
				if original == nil || !adminapi.ValidRebuildDisk(anchored) || anchored["id"] == original.Home.HomeDisk["id"] || anchored["source"] == original.Home.HomeDisk["source"] {
					return errors.New("candidate must own a new home")
				}
				candidate["home"], candidate["instanceId"] = anchored, vm.ID
				patch["vmHome"] = status.VMHome
			} else if err := tx.Users.Patch(ctx, owner.UID, map[string]any{"home": home}, &platformstate.UserFence{Revision: owner.Revision}); err != nil {
				return err
			}
			if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
				return err
			}
			return tx.FleetRegistry.Patch(ctx, id, patch, &platformstate.FleetRegistryFence{Revision: status.Revision, HasVMInstID: true})
		})
	}
	if user.Home.Computer != nil {
		guard := func() error {
			if err := d.beforeWrite(ctx, root); err != nil {
				return err
			}
			return publish()
		}
		vm, disks, err = d.rebindComputer(ctx, root, rt, opts, bridge, user, lineage, guard)
	} else {
		vm, disks, err = d.createFirstVM(ctx, root, rt, opts, bridge, user, image, publish)
	}
	if err != nil {
		return err
	}
	return publish()
}

func firstBootRecoveryBlocked(rt *platformstate.FleetRegistryRecord) bool {
	if rt != nil && rt.VMHome["durableRebuildCandidate"] != nil {
		return vmhealth.HeldCandidateBootRecoveryBlocked(rt)
	}
	return vmhealth.BootRecoveryBlocked(rt)
}

func archivedFirstBootUpgrade(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, u *platformstate.PlatformUserRecord, vmID string) bool {
	if rt == nil || u == nil || root.Allocation == nil || root.LiveRelease == nil || *root.LiveRelease >= root.DesiredRelease || root.DesiredRelease != root.LatestRelease || rt.Release != *root.LiveRelease || rt.Lifecycle != "serving" || rt.VMHome["durableRebuildCandidate"] != nil || vmID == "" {
		return false
	}
	a, l := u.Home.HomeArchive, u.ActivationLease
	return a != nil && a["phase"] == "restored" && a["gatewayId"] == root.GatewayID && a["targetGatewayId"] == root.GatewayID && a["restoredInstanceId"] == vmID && a["leaseId"] == root.Allocation.LeaseID && number(a["generation"]) == int64(root.Allocation.Generation) &&
		l["status"] == "provisioning" && l["targetGatewayId"] == root.GatewayID && l["leaseId"] == root.Allocation.LeaseID && number(l["generation"]) == int64(root.Allocation.Generation)
}

func (d *deploymentReconciler) reconcileArchivedFirstBootUpgrade(ctx context.Context, root platformstate.GatewayRoot, owner *platformstate.PlatformUserRecord, vm *compute.VmDescription) error {
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return err
	}
	if rt == nil || !archivedFirstBootUpgrade(root, rt, owner, vm.ID) {
		return errors.New("first boot superseded")
	}
	verifyUpgradeAuthority := func(tx *platformstate.Store, expectedRelHash string) (*platformstate.FleetRegistryRecord, *platformstate.PlatformUserRecord, error) {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		live, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		user, err := tx.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return nil, nil, err
		}
		if current == nil || current.Revision != root.Revision || current.DesiredStatus != "running" || current.RetirementClaim != nil || current.RuntimeRestartFence != nil ||
			live == nil || live.Revision != rt.Revision || live.VM["instanceId"] != vm.ID || live.VMStopOnPark != nil || firstBootRecoveryBlocked(live) ||
			user == nil || user.Revision != owner.Revision || !archivedFirstBootUpgrade(*current, live, user, vm.ID) ||
			checkVMStorage(*current, user) != nil || verifiedDisposal(ctx, tx, *current, user) != nil {
			return nil, nil, errors.New("first boot superseded")
		}
		if expectedRelHash != "" {
			liveRel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
			if err != nil {
				return nil, nil, err
			}
			if liveRel == nil || liveRel.PayloadHash != expectedRelHash {
				return nil, nil, errors.New("first boot superseded")
			}
		}
		if err := firstSource(ctx, tx, *current, user); err != nil {
			return nil, nil, err
		}
		return live, user, nil
	}
	if vm.Status == "TERMINATED" || vm.Status == "SUSPENDED" {
		check := func(ctx context.Context) error {
			return d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.resume-archived-upgrade", ReadOnly: true}, func(tx *platformstate.Store) error {
				_, _, err := verifyUpgradeAuthority(tx, "")
				return err
			})
		}
		vm, err = operateVM(ctx, d.vm, root, *rt, "start", check)
		if err != nil {
			return err
		}
		if err := d.recordVM(ctx, root, vm, "start"); err != nil {
			return err
		}
		rt, err = d.store.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		if rt == nil {
			return errors.New("first boot superseded")
		}
	}
	if vm.Status != "RUNNING" {
		return errors.New("waiting for a running first boot guest")
	}
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	rel, err := d.store.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	if err != nil {
		return err
	}
	if rel == nil || rel.PayloadHash != helm.CanonicalFingerprint(rel.Payload) {
		return errors.New("VM release unavailable")
	}
	previous, prevRev, err := d.store.Gateways.GetVMRuntime(ctx, id)
	if err != nil {
		return err
	}
	desiredImg, _ := adminapi.GuestImageRefs(rel.Payload)
	if desiredImg != "" && surge.ImmutableImage(vm.Metadata["gateway-image"]) != desiredImg {
		updater, ok := d.vm.(guestUpdater)
		if !ok {
			return errors.New("VM metadata updater unavailable for archived release upgrade")
		}
		if err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.publish-archived-upgrade-image", ReadOnly: true}, func(tx *platformstate.Store) error {
			_, _, err := verifyUpgradeAuthority(tx, rel.PayloadHash)
			return err
		}); err != nil {
			return err
		}
		if err := updater.PublishGuestImage(ctx, *vm, id, *root.OwnerUID, desiredImg); err != nil {
			return err
		}
		vm, err = operateVM(ctx, d.vm, root, *rt, "observe", nil)
		if err != nil {
			return err
		}
	}
	if verifyPinnedBundle(root, previous, rel, bridge) != nil {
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
		if err := d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.restage-archived-upgrade"}, func(tx *platformstate.Store) error {
			live, _, err := verifyUpgradeAuthority(tx, rel.PayloadHash)
			if err != nil {
				return err
			}
			_, curRev, err := tx.Gateways.GetVMRuntime(ctx, id)
			if err != nil {
				return err
			}
			if curRev != prevRev {
				return errors.New("first boot superseded")
			}
			if err := tx.Gateways.PutVMRuntime(ctx, id, bundle); err != nil {
				return err
			}
			instance := maps.Clone(live.VMInstance)
			if instance == nil {
				instance = map[string]any{}
			}
			maps.Copy(instance, deploymentInstance(opts, root))
			return tx.FleetRegistry.Patch(ctx, id, map[string]any{"vmInstance": instance}, &platformstate.FleetRegistryFence{Revision: live.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
		}); err != nil {
			return err
		}
		return errors.New("waiting for first guest boot proof")
	}
	return d.admitFirstVM(ctx, root, vm)
}

func (d *deploymentReconciler) admitFirstVM(ctx context.Context, root platformstate.GatewayRoot, vm *compute.VmDescription) error {
	id := root.GatewayID
	bridge, err := d.bridgeIP(ctx)
	if err != nil {
		return err
	}
	verifier, ok := d.vm.(diskVerifier)
	if !ok {
		return errors.New("VM disk evidence unavailable")
	}
	disks, err := verifier.VerifiedGuestDisks(ctx, *vm, value(root.OwnerUID), id)
	if err != nil {
		return err
	}
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.admit-first-boot"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		rt, err := tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		bundle, _, err := tx.Gateways.GetVMRuntime(ctx, id)
		if err != nil {
			return err
		}
		if failure := vmhealth.RepeatedInitFailure(rt, bundle, d.now().UnixMilli()); failure != "" {
			return errors.New("first boot guest cannot start: " + failure)
		}
		initialBoot := root.LiveRelease == nil && root.DesiredRelease == 1 && rt != nil && (rt.Release == 0 || rt.VMHome["durableRebuildCandidate"] != nil) && rt.Lifecycle == "provisioning"
		archivedUpgrade := root.LiveRelease != nil && *root.LiveRelease < root.DesiredRelease && root.DesiredRelease == root.LatestRelease && rt != nil && rt.Release == *root.LiveRelease && rt.Lifecycle == "serving" && rt.VMHome["durableRebuildCandidate"] == nil
		if current == nil || current.Revision != root.Revision || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || (!initialBoot && !archivedUpgrade) || rt == nil || rt.VM["instanceId"] != vm.ID || rt.VM["internalIp"] != vm.InternalIP || rt.VMInstance["ownerUid"] != value(root.OwnerUID) || rt.VMInstance["builderSlug"] != value(root.BuilderSlug) || rt.VMStopOnPark != nil || firstBootRecoveryBlocked(rt) {
			return errors.New("first boot superseded")
		}
		u, err := tx.Users.Get(ctx, value(root.OwnerUID))
		if err != nil {
			return err
		}
		if err := checkVMStorage(root, u); err != nil {
			return err
		}
		if archivedUpgrade {
			if !archivedFirstBootUpgrade(root, rt, u, vm.ID) || verifiedDisposal(ctx, tx, root, u) != nil {
				return errors.New("first boot superseded")
			}
		}
		candidate := nestedMap(rt.VMHome, "durableRebuildCandidate")
		if candidate != nil {
			if _, err := adminapi.RebuildCandidateOwner(ctx, tx, root, rt, d.now().UnixMilli()); err != nil {
				return err
			}
			if vm.Labels["purpose"] != "octogee-rebuild-candidate" || helm.CanonicalFingerprint(candidate["home"]) != helm.CanonicalFingerprint(disks.Home) {
				return errors.New("rebuild destination storage changed")
			}
		} else {
			if err := firstSource(ctx, tx, root, u); err != nil {
				return err
			}
			proof := nestedMap(u.Home.HomeMigration, "preparedFor")
			if root.Allocation != nil && proof["leaseId"] == root.Allocation.LeaseID && proof["operatorMoveId"] != nil && proof["bootDiskId"] != disks.BootDiskID {
				return errors.New("operator boot disk changed after rebind")
			}
			if u.Home.HomeDisk["id"] != disks.Home["id"] || u.Home.HomeDisk["source"] != disks.Home["source"] || u.Fences.RestoreFence != nil || u.Fences.ComputerRecovery != nil || u.Fences.RuntimeResetPending() {
				return errors.New("first boot storage changed")
			}
		}
		rel, err := tx.Gateways.GetRelease(ctx, id, root.DesiredRelease)
		if err != nil {
			return err
		}
		if err := verifyPinnedBundle(root, bundle, rel, bridge); err != nil {
			return err
		}
		if candidate != nil {
			if number(bundle["renderedAt"]) > number(rt.VMImages["observedAt"]) || !adminapi.HeldRebuildGuest(root, rt, rel.Payload, d.now().UnixMilli()) {
				return errors.New("waiting for a verified held candidate")
			}
			return tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": root.DesiredRelease}, &platformstate.GatewayRootFence{Revision: root.Revision})
		}
		// The original bundle predates an interrupted first boot. A fresh
		// image alone cannot make the previous supervisor's report current.
		if initialBoot && rt.VMInstance["firstOperatorHome"] != nil && rt.VM["provisioningModel"] == "SPOT" {
			boot := number(rt.VM["startedAt"])
			if boot <= 0 || number(rt.Heartbeat["startedAt"]) < boot || number(rt.Heartbeat["lastHeartbeatAt"]) < boot {
				return errors.New("waiting for current first Spot heartbeat")
			}
		}
		if !guestReady(root, rt, rel, bundle, d.now().UnixMilli()) && !heldGuest(root, rt, rel, bundle, d.now().UnixMilli(), "") {
			return errors.New("waiting for first guest boot proof")
		}
		if err := tx.Gateways.PatchRoot(ctx, id, map[string]any{"liveRelease": root.DesiredRelease}, &platformstate.GatewayRootFence{Revision: root.Revision}); err != nil {
			return err
		}
		return tx.FleetRegistry.Patch(ctx, id, map[string]any{"release": root.DesiredRelease, "lifecycle": "serving"}, &platformstate.FleetRegistryFence{Revision: rt.Revision, HasVMInstID: true, VMInstanceID: &vm.ID})
	})
	if err == nil {
		d.notifyGatewayTransition(ctx, id)
	}
	return err
}

package adminapi

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"reflect"
	"regexp"
)

var testArchiveGrant = regexp.MustCompile("^[A-Za-z0-9_-]{1,63}:[a-z][a-z0-9-]{0,62}$")

func archivePlan(ctx context.Context, tx *platformstate.Store, deps *ServerDeps, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, a *platformstate.GatewayAssignment, id string) (map[string]any, error) {
	if root == nil || ptrStringValue(root.SizingProfile) == "" || root.DesiredStatus != "paused" || root.RetirementClaim != nil || root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease {
		return nil, computerConflict("Home archive requires a settled paused isolated gateway")
	}
	cfg, err := tx.Config.GetOrchestrator(ctx)
	if err != nil {
		return nil, err
	}
	desktop := ""
	if cfg != nil {
		prof, _ := cfg.SizingProfiles[*root.SizingProfile].(map[string]any)
		spec, _ := prof["computer"].(map[string]any)
		if prof["isolation"] == "isolated" && spec["runtime"] == "gce-vm" && spec["idleStorage"] == "snapshot" {
			desktop = asString(spec["desktop"])
		}
	}
	if desktop == "" && deps.ReleaseEnvironment == "test" && testArchiveGrant.MatchString(deps.TestHomeArchiveGrant) && deps.TestHomeArchiveGrant == u.UID+":"+*root.SizingProfile {
		desktop = "x11"
	}
	if desktop != "x11" && desktop != "omarchy" {
		return nil, computerConflict("No exact parked home archive grant")
	}
	h, l, f := u.Home, u.ActivationLease, u.Fences
	mig, disk := h.HomeMigration, h.HomeDisk
	if l["status"] != "parked" || l["targetGatewayId"] != root.GatewayID || h.HomeStorage != nil || len(h.HomeErasure) > 0 || mig != nil && (mig["phase"] != "complete" || mig["target"] != nil || mig["source"] != nil || mig["copy"] != nil || mig["id"] != nil) || f.SourceTransferFence != nil || f.Migration != nil || f.RestoreFence != nil || f.RuntimeResetPending() || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" || !positiveIdentity.MatchString(asString(disk["id"])) {
		return nil, computerConflict("Home archive requires an idle owner with a retained disk")
	}
	if old := h.HomeArchive; old != nil {
		if f.ComputerRecovery == nil || old["operationId"] != id || old["gatewayId"] != root.GatewayID || old["instanceId"] != f.ComputerRecovery["instanceId"] || old["desktop"] != desktop || old["phase"] != "preparing" && old["phase"] != "snapshot-ready" {
			return nil, computerConflict("Home archive journal identity changed")
		}
		return old, nil
	}
	if f.ComputerRecovery != nil {
		return nil, computerConflict("owner is already under recovery")
	}
	returned, err := tx.Journal.GetOperation(ctx, asString(l["returnOperationId"]))
	if err != nil {
		return nil, err
	}
	if returned == nil || returned.Kind != "migrate-user" || returned.Status != "succeeded" || ptrStringValue(returned.InputUID) != u.UID || returned.Input["fromGatewayId"] != root.GatewayID || returned.Input["toGatewayId"] != a.GatewayID {
		return nil, computerConflict("Home archive requires a settled native return to Shared")
	}
	park, _ := returned.Output["nativeSourcePark"].(map[string]any)
	if park["parked"] != "stopped" && park["parked"] != "suspended" {
		return nil, computerConflict("Home archive lacks the parked VM receipt")
	}
	rt, err := tx.FleetRegistry.Get(ctx, root.GatewayID)
	if err != nil {
		return nil, err
	}
	vm := h.Computer
	spec, _ := vm["vmSpec"].(map[string]any)
	if rt != nil {
		vm, spec = rt.VM, rt.VMSpec
		if ptrStringValue(rt.Runtime) != "gce-vm" || vm["status"] != "TERMINATED" && vm["status"] != "STOPPED" && vm["status"] != "SUSPENDED" {
			return nil, computerConflict("Home archive requires a stopped VM")
		}
	} else if vm["gatewayId"] != root.GatewayID || vm["disposable"] != nil || h.ProjectStorageNativeBoot != nil && *h.ProjectStorageNativeBoot || f.PendingNativeSchedulerRetirement != nil {
		return nil, computerConflict("Home archive requires a durable parked VM")
	}
	if spec["desktop"] != desktop || !positiveIdentity.MatchString(asString(vm["instanceId"])) || vm["zone"] != disk["zone"] || asString(vm["zone"]) == "" || asString(vm["instanceName"]) == "" {
		return nil, computerConflict("Home archive lacks the parked VM observation")
	}
	source := map[string]any{"zone": vm["zone"], "instanceName": vm["instanceName"], "homeDiskId": disk["id"]}
	plan := map[string]any{"phase": "preparing", "operationId": id, "gatewayId": root.GatewayID, "instanceId": vm["instanceId"], "source": source, "desktop": desktop}
	if c := f.PendingNativeSchedulerRetirement; c != nil || returned.SchedulerHandoff != nil {
		ok, e := ConfirmedSchedulerRetirement(ctx, tx, *u)
		if e != nil {
			return nil, e
		}
		if c == nil || !ok || c["returnOperationId"] != returned.ID || c["zone"] != vm["zone"] || c["instanceName"] != vm["instanceName"] || c["homeDiskId"] != disk["id"] || c["homeDiskSource"] != disk["source"] {
			return nil, computerConflict("Home archive requires the terminal native scheduler receipt for this home")
		}
		if c["instanceId"] != vm["instanceId"] {
			image, _ := disk["bootImage"].(map[string]any)
			prev, _ := image["sourceComputer"].(map[string]any)
			if image["homeAdmission"] != true || image["homeId"] != disk["id"] || asString(image["operationId"]) == "" || prev["gatewayId"] != root.GatewayID || prev["name"] != c["instanceName"] || prev["zone"] != c["zone"] || prev["instanceId"] != c["instanceId"] && !reflect.DeepEqual(c, image["nativeSchedulerRetirement"]) {
				return nil, computerConflict("Home archive lacks exact parked scheduler replacement lineage")
			}
		}
		plan["nativeSchedulerRetirement"] = c
	}
	return plan, nil
}

// RecheckArchiveGrant validates the exact deployment grant at each side
// effect. An operator request does not permanently authorize disposal.
func RecheckArchiveGrant(ctx context.Context, tx *platformstate.Store, env, grant string, u *platformstate.PlatformUserRecord, root *platformstate.GatewayRoot, a *platformstate.GatewayAssignment, id string) error {
	_, err := archivePlan(ctx, tx, &ServerDeps{ReleaseEnvironment: env, TestHomeArchiveGrant: grant}, u, root, a, id)
	return err
}

// ArchivedHomeProof requires both the durable snapshot identity and the
// original successful journal. A missing runtime alone proves nothing.
func ArchivedHomeProof(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) error {
	refused := retirementRefusal("archived home ownership or zero-disk proof changed")
	if u == nil {
		return refused
	}
	a := u.Home.HomeArchive
	id, opID := asString(a["gatewayId"]), asString(a["operationId"])
	snapshot, _ := a["snapshot"].(map[string]any)
	if !isValidGatewayID(id) || opID == "" || !positiveIdentity.MatchString(asString(a["instanceId"])) || !positiveIdentity.MatchString(asString(snapshot["id"])) || snapshot["name"] != "home-archive-"+opID || !positiveIdentity.MatchString(asString(snapshot["sourceDiskId"])) || asString(snapshot["sourceDisk"]) == "" {
		return refused
	}
	switch a["phase"] {
	case "archived", "restoring":
		if u.Home.Computer != nil || u.Home.HomeDisk["source"] != snapshot["sourceDisk"] || u.Home.HomeDisk["id"] != snapshot["sourceDiskId"] {
			return refused
		}
	case "restored":
		disk, _ := a["restoredDisk"].(map[string]any)
		if disk["id"] == nil || u.Home.HomeDisk["id"] != disk["id"] || u.Home.HomeDisk["source"] != disk["source"] || disk["id"] == snapshot["sourceDiskId"] {
			return refused
		}
	default:
		return refused
	}
	op, e := tx.Journal.GetOperation(ctx, opID)
	if e != nil {
		return e
	}
	if op == nil || op.Kind != "gateway-vm" || op.Status != "succeeded" || ptrStringValue(op.Origin) != "operator" && !(ptrStringValue(op.Origin) == "automatic" && ptrStringValue(op.CreatedBy) == returnedArchiveActor) || ptrStringValue(op.InputUID) != u.UID || ptrStringValue(op.GatewayID) != id || op.Input["action"] != "archive" || op.Input["ownerUid"] != u.UID || op.Input["expectedInstanceId"] != a["instanceId"] || op.Input["expectedGatewayId"] != id || op.Output["zeroProvisionedDisks"] != true || !reflect.DeepEqual(op.Output["snapshot"], snapshot) {
		return refused
	}
	return nil
}

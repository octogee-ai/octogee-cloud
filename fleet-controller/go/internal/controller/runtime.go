package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

var numericID = regexp.MustCompile(`^[0-9]+$`)

func checkVMStorage(root platformstate.GatewayRoot, u *platformstate.PlatformUserRecord) error {
	if u == nil || u.UID == "" || u.UID != value(root.OwnerUID) || value(root.BuilderSlug) == "" || value(root.BuilderSlug) != value(u.Slug) {
		return errors.New("isolated storage owner missing")
	}
	home := u.Home.HomeStorage
	if home == nil {
		return nil
	}
	disk, _ := home["disk"].(map[string]any)
	if home["runtime"] != "gce-vm" || !numericID.MatchString(textField(disk, "id")) || textField(disk, "source") == "" || u.Home.HomeDisk["id"] != disk["id"] || u.Home.HomeDisk["source"] != disk["source"] {
		return errors.New("isolated primary home differs from retained storage")
	}
	return nil
}
func gatewayComputer(root platformstate.GatewayRoot, profiles map[string]any, stamped bool) (map[string]any, error) {
	name, tier := value(root.SizingProfile), valueOr(value(root.SizingTier), "s")
	var policy map[string]any
	for key, v := range profiles {
		p, _ := v.(map[string]any)
		if p["isolation"] != "isolated" || name != "" && name != key || name == "" && p["sizingTier"] != tier {
			continue
		}
		c, _ := p["computer"].(map[string]any)
		if stamped && c["runtime"] != "gce-vm" {
			continue
		}
		if c["runtime"] != "cluster" && c["runtime"] != "gce-vm" {
			return nil, errors.New("invalid isolated runtime policy")
		}
		if policy != nil && !reflect.DeepEqual(policy, c) {
			return nil, fmt.Errorf("conflicting isolated runtime policies for tier %s", tier)
		}
		policy = c
	}
	if policy == nil && !stamped {
		return nil, errors.New("missing isolated sizing policy")
	}
	return policy, nil
}
func vmSpec(raw string, prior, computer map[string]any) (map[string]any, error) {
	var spec map[string]any
	if json.Unmarshal([]byte(raw), &spec) != nil || spec == nil {
		return nil, errors.New("invalid GATEWAY_VM_SPEC_JSON")
	}
	maps.Copy(spec, prior)
	boot, _ := computer["bootDisk"].(map[string]any)
	bootType := boot["type"]
	if boot != nil && textField(boot, "type") == "" {
		bootType = "pd-balanced"
	}
	spec["diskSizeGb"], spec["bootDiskType"], spec["homeDiskSizeGb"] = boot["sizeGb"], bootType, computer["homeSizeGiB"]
	for _, key := range []string{"machineType", "desktop", "provisioningModel"} {
		spec[key] = computer[key]
	}
	for _, key := range []string{"machineType", "imageFamily", "serviceAccountEmail", "subnetwork"} {
		if textField(spec, key) == "" {
			return nil, fmt.Errorf("VM spec needs %s", key)
		}
	}
	if number(spec["diskSizeGb"]) <= 0 || number(spec["homeDiskSizeGb"]) <= 0 || spec["desktop"] != "omarchy" && spec["desktop"] != "x11" || spec["bootDiskType"] != "pd-ssd" && spec["bootDiskType"] != "pd-balanced" || spec["provisioningModel"] != "SPOT" && spec["provisioningModel"] != "STANDARD" {
		return nil, errors.New("invalid VM sizing policy")
	}
	zones, _ := spec["zones"].([]any)
	if len(zones) == 0 {
		return nil, errors.New("VM spec has no zones")
	}
	seen := map[string]bool{}
	for _, zone := range zones {
		z, _ := zone.(string)
		if z == "" || seen[z] {
			return nil, errors.New("missing or duplicate VM zone")
		}
		seen[z] = true
	}
	if rawOS, ok := spec["openshell"]; ok && rawOS != nil {
		if _, err := decodeOpenShellAny(rawOS); err != nil {
			return nil, fmt.Errorf("invalid VM spec openshell config: %w", err)
		}
	}
	return spec, nil
}

func gatewayRuntime(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, cluster bool) (string, error) {
	isolated := root.GatewayClass == "isolated"
	ephemeral := root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil
	if ephemeral && !isolated {
		return "", errors.New("ephemeral home requires an isolated gateway")
	}
	if rt != nil {
		if rt.GatewayID != root.GatewayID {
			return "", errors.New("runtime gateway mismatch")
		}
		observed := rt.Kubernetes
		cluster = cluster || ((observed["status"] == "ready" || observed["status"] == "not-ready") && number(observed["totalPods"]) > 0)
		if value(rt.Runtime) == "gce-vm" {
			if !isolated || ephemeral || cluster {
				return "", errors.New("conflicting Kubernetes and VM runtimes")
			}
			return "gce-vm", nil
		}
		if rt.VM != nil || rt.VMInstance != nil {
			return "", errors.New("VM observed without a VM runtime stamp")
		}
		if rt.Runtime != nil {
			if *rt.Runtime != "cluster" {
				return "", errors.New("invalid runtime stamp")
			}
			return "cluster", nil
		}
		cluster = cluster || (rt.Helm["releaseName"] == helm.ReleaseNameForGateway(root.GatewayID) && rt.Helm["deploymentName"] == "octogee-gateway-"+root.GatewayID && number(rt.Helm["lastAppliedAt"]) > 0)
	}
	if !isolated || ephemeral || cluster {
		return "cluster", nil
	}
	return "", nil
}

func (d *deploymentReconciler) stampRuntime(ctx context.Context, root platformstate.GatewayRoot, cluster bool) (*platformstate.FleetRegistryRecord, error) {
	id := root.GatewayID
	rt, err := d.store.FleetRegistry.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	kind, err := gatewayRuntime(root, rt, cluster)
	if err != nil {
		return nil, err
	}
	if rt != nil && kind == "cluster" && rt.Runtime != nil {
		return rt, nil
	}
	var changed bool
	err = d.store.Transaction(ctx, platformstate.TransactionOptions{Label: "gateway-runtime.stamp"}, func(tx *platformstate.Store) error {
		current, err := tx.Gateways.GetRoot(ctx, id)
		if err != nil {
			return err
		}
		if current == nil || current.Revision != root.Revision || current.DesiredStatus == "retired" || current.RetirementClaim != nil {
			return errors.New("gateway changed while stamping runtime")
		}
		rt, err = tx.FleetRegistry.Get(ctx, id)
		if err != nil {
			return err
		}
		kind, err = gatewayRuntime(root, rt, cluster)
		if err != nil {
			return err
		}
		patch := map[string]any{}
		if kind != "cluster" {
			cfg, err := tx.Config.GetOrchestrator(ctx)
			if err != nil {
				return err
			}
			var profiles, prior map[string]any
			if cfg != nil {
				profiles = cfg.SizingProfiles
			}
			if rt != nil {
				prior = rt.VMSpec
			}
			policy, err := gatewayComputer(root, profiles, kind == "gce-vm")
			if err != nil {
				return err
			}
			if kind == "" {
				kind = textField(policy, "runtime")
			}
			if kind == "gce-vm" {
				owner, err := tx.Users.Get(ctx, value(root.OwnerUID))
				if err != nil {
					return err
				}
				if err := checkVMStorage(root, owner); err != nil {
					return err
				}
				if policy != nil {
					spec, err := vmSpec(d.env["GATEWAY_VM_SPEC_JSON"], prior, policy)
					if err != nil {
						return err
					}
					if !reflect.DeepEqual(prior, spec) {
						patch["vmSpec"] = spec
					}
				} else if prior == nil {
					return errors.New("missing VM sizing policy and prior spec")
				}
			}
		}
		if rt == nil || rt.Runtime == nil {
			patch["runtime"] = kind
		}
		changed = len(patch) != 0
		if !changed {
			return nil
		}
		if rt != nil {
			return tx.FleetRegistry.Patch(ctx, id, patch, &platformstate.FleetRegistryFence{Revision: rt.Revision})
		}
		initial := initialRegistry(id, d.now().UnixMilli())
		maps.Copy(initial, patch)
		return tx.FleetRegistry.Create(ctx, initial)
	})
	if err != nil {
		return nil, err
	}
	if changed {
		return d.store.FleetRegistry.Get(ctx, id)
	}
	return rt, nil
}

func initialRegistry(id string, now int64) map[string]any {
	return map[string]any{"gatewayId": id, "release": 0, "lifecycle": "provisioning", "createdAt": now, "createdByOperationId": nil, "helm": map[string]any{}, "heartbeat": map[string]any{"status": "unknown", "lastHeartbeatAt": nil, "version": nil, "openclawVersion": nil, "internalUrl": nil, "startedAt": nil, "mountedCustomers": []string{}, "migratingIn": []string{}}, "lastError": map[string]any{"message": nil, "at": nil}}
}

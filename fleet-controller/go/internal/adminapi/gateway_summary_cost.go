package adminapi

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

// Mirror shared/types/sizing.ts and shared/types/cost-estimator.ts. Keep
// fractional dollars until rounding each displayed amount independently.
type summaryPreset struct{ cpu, memory, ephemeral, target, typical int }

var summaryPresets = map[string]summaryPreset{
	"s": {1, 4, 4, 1, 1},
	"m": {2, 8, 5, 2, 3},
	"l": {4, 16, 5, 4, 6},
}

var summaryE2 = regexp.MustCompile("^e2-(standard|highmem|highcpu)-([0-9]+)$")

func summaryE2Rate(machine string) float64 {
	var cpu, memory float64
	switch machine {
	case "e2-micro":
		cpu, memory = .25, 1
	case "e2-small":
		cpu, memory = .5, 2
	case "e2-medium":
		cpu, memory = 1, 4
	default:
		match := summaryE2.FindStringSubmatch(machine)
		if match == nil {
			return 0
		}
		n, err := strconv.Atoi(match[2])
		if err != nil {
			return 0
		}
		cpu = float64(n)
		memory = cpu * map[string]float64{"standard": 4, "highmem": 8, "highcpu": 1}[match[1]]
	}
	return (cpu*.021811 + memory*.002923) * 730
}

func summaryCentralZone(rt platformstate.FleetRegistryRecord) bool {
	central := func(s string) bool { return strings.HasPrefix(s, "us-central1-") }
	if z, ok := rt.VM["zone"].(string); ok {
		return central(z)
	}
	zones := 0
	switch list := rt.VMSpec["zones"].(type) {
	case []any:
		for _, v := range list {
			if z, ok := v.(string); ok {
				if !central(z) {
					return false
				}
				zones++
			}
		}
	case []string:
		for _, z := range list {
			if !central(z) {
				return false
			}
			zones++
		}
	}
	return zones > 0
}

func summaryDiskPrice(kind, size any) (float64, bool) {
	rate, found := map[string]float64{"pd-standard": .04, "pd-balanced": .1, "pd-ssd": .17}[asString(kind)]
	n, ok := parseJSONNumberFloat64(size)
	return n * rate, found && ok && n >= 0 && !math.IsInf(n, 0)
}

func summaryVMPrice(rt platformstate.FleetRegistryRecord, owner string, users []platformstate.PlatformUserRecord) (float64, float64, bool) {
	if !summaryCentralZone(rt) {
		return 0, 0, false
	}
	spec := rt.VMSpec
	compute := summaryE2Rate(asString(spec["machineType"]))
	bootType := spec["bootDiskType"]
	if bootType == nil {
		// Pre-existing VM specs created before bootDiskType was stamped used pd-ssd.
		// Newly provisioned VMs explicitly record pd-balanced via compute.DefaultBootDiskType.
		bootType = "pd-ssd"
	}
	boot, ok := summaryDiskPrice(bootType, spec["diskSizeGb"])
	if !ok || compute == 0 {
		return 0, 0, false
	}
	homeType, homeSize := any("pd-balanced"), spec["homeDiskSizeGb"]
	for i := range users {
		u := &users[i]
		if owner == "" || u.UID != owner {
			continue
		}
		disk := u.Home.HomeDisk
		if kind, typed := disk["diskType"].(string); typed {
			if size, valid := parseJSONNumberFloat64(disk["sizeGb"]); valid && size >= 0 && !math.IsInf(size, 0) {
				homeType, homeSize = kind, size
			}
		}
		break
	}
	home, ok := summaryDiskPrice(homeType, homeSize)
	return compute, boot + home, ok
}

func summarySizing(root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, users []platformstate.PlatformUserRecord, diag kube.GatewayPodDiagnostics) (map[string]any, map[string]any) {
	tier, source := ptrStringValue(root.SizingTier), "explicit"
	if _, ok := summaryPresets[tier]; !ok {
		tier, source = "m", "class-default"
		if root.GatewayClass == "isolated" {
			tier = "s"
		}
	}
	preset := summaryPresets[tier]
	var ephemeral any
	scratch := preset.ephemeral
	if a := root.Allocation; a != nil && a.Kind == "disposable-builder" && a.SchemaVersion == 1 && a.Generation > 0 && a.LeaseID != "" && a.ClaimedByUID != "" && ptrIntValue(a.EphemeralHomeGiB) > 0 {
		ephemeral = *a.EphemeralHomeGiB
		scratch = *a.EphemeralHomeGiB + 3
	}
	// A pod includes the edge sidecar (100m CPU, 64Mi RAM, 1Gi storage).
	base := ((float64(preset.cpu)+.1)*.0445 + (float64(preset.memory)+.0625)*.0049225) * 730
	disk := (float64(scratch) + 1) * .0000548 * 730
	spot, origin, basis, discount := root.GatewayClass == "isolated", "class-default", "size", .3
	model := asString(rt.VM["provisioningModel"])
	if model != "SPOT" && model != "STANDARD" {
		model = asString(rt.VMSpec["provisioningModel"])
	}
	if ptrStringValue(rt.Runtime) == "gce-vm" && rt.VMSpec != nil && (model == "SPOT" || model == "STANDARD") {
		spot, origin = model == "SPOT", "vm"
		if cpu, storage, ok := summaryVMPrice(rt, ptrStringValue(root.OwnerUID), users); ok {
			base, disk, basis, discount = cpu, storage, "vm", .6
		}
	} else if diag.OnDemandPods > 0 || diag.SpotPods > 0 {
		spot, origin = diag.OnDemandPods == 0, "kubernetes"
	}
	if root.DesiredStatus == "paused" {
		base = 0
		if basis == "size" {
			disk = 0
		}
	}
	mode, multiplier := "on-demand", 1.0
	if spot {
		mode, multiplier = "spot", discount
	}
	compute := base * multiplier
	round := func(n float64) int { return int(math.Round(n)) }
	perUser := compute + disk
	if basis == "vm" {
		perUser = math.Round(perUser)
	}
	cost := map[string]any{
		"compute": round(compute), "onDemandCompute": round(base), "storage": round(disk), "total": round(compute + disk), "onDemandTotal": round(base + disk),
		"pricingMode": mode, "basis": basis, "savings": max(0, round(base)-round(compute)),
		"perUserAtTarget": round(perUser / float64(preset.target)), "perUserAtTypical": round(perUser / float64(preset.typical)),
	}
	resources := map[string]any{"cpu": fmt.Sprintf("%dm", preset.cpu*1000), "memory": fmt.Sprintf("%dGi", preset.memory)}
	return map[string]any{
		"tier": tier, "resolvedFrom": source, "ephemeralHomeGiB": ephemeral, "monthlyCostUsd": cost,
		"capacity":  map[string]any{"targetActiveUsers": preset.target, "typicalUsers": preset.typical},
		"resources": map[string]any{"requests": resources, "limits": resources},
	}, map[string]any{"type": mode, "source": origin, "priceMultiplier": multiplier}
}

package adminapi

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func isolatedImage(payload map[string]any) map[string]any {
	profiles, ok := payload["profileImages"].(map[string]any)
	if !ok {
		return payload
	}
	iso, _ := profiles["isolated"].(map[string]any)
	if iso == nil {
		iso, _ = profiles["builder"].(map[string]any)
	}
	return iso
}

func GuestInstalled(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt != nil && rt.Release == *root.LiveRelease && GuestRunsRelease(root, rt, payload, now)
}

func GuestRunsRelease(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return guestReleaseMatches(root, rt, payload, now, false)
}

func RebuiltGuestInstalled(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64) bool {
	return rt != nil && root.LiveRelease != nil && *root.LiveRelease == root.DesiredRelease && rt.Release == root.DesiredRelease && rt.VMHome["durableRebuildCandidate"] != nil && guestReleaseMatches(root, rt, payload, now, true)
}

func guestReleaseMatches(root platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, payload map[string]any, now int64, allowPrepared bool) bool {
	if root.GatewayClass != "isolated" || rt == nil || ptrStringValue(rt.Runtime) != "gce-vm" || !sourceSHAPattern.MatchString(asString(payload["openclawSourceSha"])) {
		return false
	}
	id := asString(rt.VM["instanceId"])
	observed, ok := parseJSONNumberInt64(rt.VMImages["observedAt"])
	started, _ := parseJSONNumberInt64(rt.VM["startedAt"])
	if !ok || id == "" || rt.VMImages["instanceId"] != id || observed < started || observed > now {
		return false
	}
	switch root.DesiredStatus {
	case "paused":
		if rt.VM["status"] != "SUSPENDED" {
			return false
		}
	case "running":
		heartbeat, ok := parseJSONNumberInt64(rt.Heartbeat["lastHeartbeatAt"])
		if !ok || rt.VM["status"] != "RUNNING" || now-observed > 180000 || (rt.Lifecycle != "serving" && !(rt.Lifecycle == "provisioning" && (allowPrepared || root.LiveRelease == nil && rt.Release == 0 && root.DesiredRelease == 1))) || rt.Heartbeat["status"] != "ready" || heartbeat > now || now-heartbeat > 180000 || rt.OpenClawHealthyBuild != payload["openclawSourceSha"] {
			return false
		}
	default:
		return false
	}
	return guestImageProof(rt, payload)
}

func guestImageProof(rt *platformstate.FleetRegistryRecord, payload map[string]any) bool {
	return guestImageState(rt, payload, true)
}

func guestImageState(rt *platformstate.FleetRegistryRecord, payload map[string]any, running bool) bool {
	var containers []struct {
		Name           string
		Running        *bool
		ImageReference string
		Digests        []string
	}
	raw, err := json.Marshal(rt.VMImages["containers"])
	if err != nil || json.Unmarshal(raw, &containers) != nil || len(containers) != 2 {
		return false
	}
	edge, _ := payload["gatewayEdgeImage"].(map[string]any)
	remaining := map[string]map[string]any{"gateway": isolatedImage(payload), "gateway-edge": edge}
	for _, c := range containers {
		part := remaining[c.Name]
		delete(remaining, c.Name)
		repo := asString(part["imageRepository"])
		_, digest, _ := strings.Cut(asString(part["imageTag"]), "@")
		ref, got, _ := strings.Cut(c.ImageReference, "@")
		if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
			ref = ref[:i]
		}
		if c.Running == nil || *c.Running != running || repo == "" || !digestPattern.MatchString(digest) || repo != ref || got != digest || len(c.Digests) > 16 || !slices.ContainsFunc(c.Digests, func(d string) bool { return strings.HasSuffix(d, "@"+digest) }) {
			return false
		}
	}
	return len(remaining) == 0
}

package fleetbroker

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

var (
	imageReference = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)
	imageDigest    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
	recoveryPoint  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[a-f0-9]{32}$`)
	generationRe   = regexp.MustCompile(`^[1-9][0-9]*$`)
)

func vmContainerImageRow(row map[string]any, allowName func(string) bool) (map[string]any, string, bool) {
	name, _ := row["name"].(string)
	running, ok := row["running"].(bool)
	ref, valid := row["imageReference"].(string)
	digests, array := row["digests"].([]any)
	if !allowName(name) || !ok || !valid || len(ref) > 1024 || !array || len(digests) > 16 {
		return nil, "", false
	}
	if ref == "" && (running || len(digests) != 0) || ref != "" && !imageReference.MatchString(ref) {
		return nil, "", false
	}
	for _, item := range digests {
		digest, _ := item.(string)
		if len(digest) > 1024 || !imageDigest.MatchString(digest) {
			return nil, "", false
		}
	}
	return map[string]any{"name": name, "imageReference": ref, "digests": digests, "running": running}, name, true
}

func vmImageSample(raw any) ([]any, map[string]any, bool) {
	obj := asObject(raw)
	rows, _ := obj["containers"].([]any)
	if len(rows) != 2 {
		return nil, nil, false
	}
	seen := map[string]bool{}
	out := make([]any, 0, 2)
	for _, item := range rows {
		entry, name, ok := vmContainerImageRow(asObject(item), func(n string) bool {
			return (n == "gateway" || n == "gateway-edge") && !seen[n]
		})
		if !ok {
			return nil, nil, false
		}
		out = append(out, entry)
		seen[name] = true
	}
	var agent map[string]any
	if rawAgent, exists := obj["agent"]; exists && rawAgent != nil {
		entry, _, ok := vmContainerImageRow(asObject(rawAgent), func(n string) bool { return n == "agent" })
		if !ok {
			return nil, nil, false
		}
		agent = entry
	}
	return out, agent, true
}

func vmInitFailure(sample map[string]any) (map[string]any, bool) {
	version, _ := sample["bundleVersion"].(string)
	text, _ := sample["error"].(string)
	rendered, hasRendered := integer(sample["renderedAt"])
	failures, hasFailures := integer(sample["failures"])
	if version == "" || len(version) > 128 || text == "" || len(text) > 2048 || strings.ContainsFunc(text, unicode.IsControl) || !hasRendered || !hasFailures || failures < 1 {
		return nil, false
	}
	return map[string]any{"bundleVersion": version, "renderedAt": rendered, "failures": failures, "error": servicelogger.RedactSecrets(text, false)}, true
}

const (
	vmImagesRefreshIntervalMs       = 90_000
	vmBootRecoveryRefreshIntervalMs = 600_000
	vmBootRecoveryFreeBytesDelta    = 256 << 20
	vmBootRecoveryMinFreeBytes      = 2 << 30
)

func vmImagesUnchanged(existing map[string]any, instance string, containers []any) bool {
	return existing != nil && existing["instanceId"] == instance && sameRecoveryValue(existing["containers"], containers)
}

func vmBootRecoveryUnchanged(existing map[string]any, instance string, point any, retained, free int64, ready bool, version string) bool {
	if existing == nil || existing["instanceId"] != instance {
		return false
	}
	oldFree, ok := integer(existing["freeBytes"])
	if !ok {
		return false
	}
	diff := free - oldFree
	if diff < 0 {
		diff = -diff
	}
	return sameRecoveryValue(existing["currentPointId"], point) &&
		sameInt(existing["retainedPoints"], retained) &&
		existing["ready"] == ready &&
		existing["bundleVersion"] == version &&
		(oldFree < vmBootRecoveryMinFreeBytes) == (free < vmBootRecoveryMinFreeBytes) &&
		diff < vmBootRecoveryFreeBytesDelta
}

func vmReports(body map[string]any, rt *platformstate.FleetRegistryRecord, instance string, bundle map[string]any, now int64) (map[string]any, string) {
	patch := map[string]any{}
	if raw, ok := body["images"]; ok {
		containers, agent, valid := vmImageSample(raw)
		if !valid {
			return nil, "invalid_image_sample"
		}
		// Reports arrive before fetching the next bundle. Drop an acknowledgement
		// for the previous version without blocking delivery of the new one.
		images := map[string]any{"containers": containers, "instanceId": instance, "observedAt": now}
		if agent != nil {
			images["agent"] = agent
		}
		if value, exists := asObject(raw)["openShell"]; exists {
			sample := asObject(value)
			version, _ := sample["bundleVersion"].(string)
			available, hasAvailable := sample["available"].(bool)
			enabled, hasEnabled := sample["enabled"].(bool)
			ready, hasReady := sample["ready"].(bool)
			if version == "" || len(version) > 128 || !hasAvailable || !hasEnabled || !hasReady {
				return nil, "invalid_openshell_sample"
			}
			if version == bundle["version"] {
				images["openShell"] = map[string]any{"available": available, "enabled": enabled, "ready": ready, "bundleVersion": version}
			}
		}
		if value, exists := asObject(raw)["initFailure"]; exists {
			failure, valid := vmInitFailure(asObject(value))
			if !valid {
				return nil, "invalid_init_failure"
			}
			rendered, _ := integer(bundle["renderedAt"])
			if failure["bundleVersion"] == bundle["version"] && failure["renderedAt"] == rendered {
				images["initFailure"] = failure
			}
		}
		previous, hasPrevious := integer(rt.VMImages["observedAt"])
		if rt.VMImages["instanceId"] != instance || (previous <= now && (!hasPrevious || candidatePreparing(rt) || rt.Lifecycle != "serving" || !vmImagesUnchanged(rt.VMImages, instance, containers) || !sameRecoveryValue(rt.VMImages["agent"], images["agent"]) || !sameRecoveryValue(rt.VMImages["openShell"], images["openShell"]) || !sameRecoveryValue(rt.VMImages["initFailure"], images["initFailure"]) || now-previous >= vmImagesRefreshIntervalMs)) {
			patch["vmImages"] = images
		}
	}
	if raw, ok := body["bootRecovery"]; ok {
		sample := asObject(raw)
		retained, valid := integer(sample["retainedPoints"])
		free, ok := integer(sample["freeBytes"])
		ready, flag := sample["ready"].(bool)
		version, _ := sample["bundleVersion"].(string)
		point, exists := sample["currentPointId"]
		id, _ := point.(string)
		if version == "" || !valid || retained < 0 || retained > 1000 || !ok || free < 0 || !flag || !exists || point != nil && !recoveryPoint.MatchString(id) {
			return nil, "invalid_boot_recovery_sample"
		}
		previous, hasPrevious := integer(rt.VMBootRecovery["observedAt"])
		if previous <= now && (!ready || bundle["version"] == version) && (!hasPrevious || rt.Lifecycle != "serving" || !vmBootRecoveryUnchanged(rt.VMBootRecovery, instance, point, retained, free, ready, version) || now-previous >= vmBootRecoveryRefreshIntervalMs) {
			patch["vmBootRecovery"] = map[string]any{"currentPointId": point, "retainedPoints": retained, "freeBytes": free, "ready": ready, "bundleVersion": version, "instanceId": instance, "observedAt": now}
		}
	}
	if raw, ok := body["preempted"]; ok {
		if raw != true {
			return nil, "invalid_preemption_notice"
		}
		patch["vmPreemption"] = map[string]any{"instanceId": instance, "announcedAt": now}
	}
	if raw, ok := body["disk"]; ok {
		disk := asObject(raw)
		size, valid := integer(disk["sizeBytes"])
		free, ok := integer(disk["freeBytes"])
		if !valid || size <= 0 || !ok || free < 0 || free > size {
			return nil, "invalid_disk_sample"
		}
		sample := map[string]any{"sizeBytes": size, "freeBytes": free, "instanceId": instance, "observedAt": now}
		// The boot disk is where images are pulled. Older agents do not report it.
		bootSize, bootFree := int64(0), int64(0)
		if disk["bootSizeBytes"] != nil || disk["bootFreeBytes"] != nil {
			bootSize, valid = integer(disk["bootSizeBytes"])
			bootFree, ok = integer(disk["bootFreeBytes"])
			if !valid || bootSize <= 0 || !ok || bootFree < 0 || bootFree > bootSize {
				return nil, "invalid_disk_sample"
			}
			sample["bootSizeBytes"], sample["bootFreeBytes"] = bootSize, bootFree
		}
		last, _ := integer(rt.VMDisk["observedAt"])
		oldFree, _ := integer(rt.VMDisk["freeBytes"])
		oldSize, _ := integer(rt.VMDisk["sizeBytes"])
		oldBootFree, _ := integer(rt.VMDisk["bootFreeBytes"])
		oldBootSize, _ := integer(rt.VMDisk["bootSizeBytes"])
		if rt.VMDisk["instanceId"] != instance || oldSize <= 0 || now-last >= 600000 || oldFree*100/oldSize != free*100/size ||
			oldBootSize != bootSize || oldBootFree>>30 != bootFree>>30 {
			patch["vmDisk"] = sample
		}
	}
	return patch, ""
}

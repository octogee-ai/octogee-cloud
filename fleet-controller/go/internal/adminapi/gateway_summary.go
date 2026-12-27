package adminapi

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

var (
	summaryProcessMove = regexp.MustCompile("^(mig|surge)-[A-Za-z0-9_-]{1,200}$")
	summaryProduct     = regexp.MustCompile("(?i)^openclaw\\s+")
	summaryVersionTag  = regexp.MustCompile("^[0-9a-f]{7,40}-oc(.+)$")
)

func summaryOpenClawVersion(report, tag string) any {
	v := summaryProduct.ReplaceAllString(strings.TrimSpace(report), "")
	if i := strings.LastIndexByte(v, '('); i >= 0 && strings.HasSuffix(v, ")") {
		v = v[:i]
	}
	if v = strings.TrimSpace(v); v != "" && v != "unknown" {
		return v
	}
	if m := summaryVersionTag.FindStringSubmatch(tag); m != nil {
		return m[1]
	}
	return nil
}

func summaryStatusReason(status string, raw any) any {
	report, _ := raw.(map[string]any)
	id, hasID := report["migrationId"]
	if status != "booting" || len(report) != 2 || !hasID || id != nil && !summaryProcessMove.MatchString(asString(id)) {
		return nil
	}
	switch report["state"] {
	case "held", "hydrated":
		if id != nil {
			return "OpenClaw is held for move " + asString(id)
		}
		return "OpenClaw is held with no move in progress"
	case "unavailable":
		return "The OpenClaw supervisor is not answering; it is still preparing or has failed"
	case "starting":
		return "OpenClaw is starting"
	case "serving":
		return "OpenClaw is running; startup checks are not finished"
	}
	return nil
}

func summaryTime(raw any, now int64) (any, any) {
	at, ok := parseJSONNumberInt64(raw)
	if !ok {
		return nil, nil
	}
	return time.UnixMilli(at).UTC().Format("2006-01-02T15:04:05.000Z"), now - at
}

func summaryReplacements(history map[string]any, now int64) any {
	total, ok := parseJSONNumberInt64(history["total"])
	if !ok || total < 0 || total > 1<<53-1 {
		return nil
	}
	out := map[string]any{"total": total, "lastAgeMs": nil}
	for _, k := range []string{"lastVacatedPodUid", "lastVacatedNodeName", "lastVacatedInstanceId", "lastVacatedNodePool"} {
		v, found := history[k]
		_, str := v.(string)
		if !found || v != nil && !str {
			return nil
		}
		if k != "lastVacatedPodUid" {
			out[k] = v
		}
	}
	if raw, exists := history["lastAt"]; !exists {
		return nil
	} else if raw != nil {
		last, ok := parseJSONNumberInt64(raw)
		if !ok {
			return nil
		}
		out["lastAgeMs"] = max(int64(0), now-last)
	}
	const day = 86400000
	recent, ok := history["recentAt"].([]any)
	if !ok {
		return nil
	}
	today, week := 0, 0
	for _, raw := range recent {
		at, ok := parseJSONNumberInt64(raw)
		if !ok {
			return nil
		}
		if age := now - at; age >= 0 && age < 7*day {
			week++
			if age < day {
				today++
			}
		}
	}
	out["count24h"], out["count7d"], out["warn"] = today, week, today >= 3
	return out
}

func summaryHandoffs(entry map[string]any, id string, assignments []platformstate.GatewayAssignment) {
	slugs := []string{}
	progress := map[string][]map[string]any{}
	for _, a := range assignments {
		if a.GatewayID != id {
			continue
		}
		slugs = append(slugs, a.Slug)
		if len(a.HandoffProgress) == 0 {
			continue
		}
		newest := a.HandoffProgress[0]
		for _, p := range a.HandoffProgress[1:] {
			at, _ := parseJSONNumberInt64(p["at"])
			previous, _ := parseJSONNumberInt64(newest["at"])
			if at > previous {
				newest = p
			}
		}
		if a.State != "serving" || newest["status"] == "failed" {
			progress[a.Slug] = a.HandoffProgress
		}
	}
	slices.Sort(slugs)
	entry["assignedCount"], entry["assignedUsers"], entry["handoffProgress"] = len(slugs), slugs, progress
}

// Retain the extra Go CLI fields while projecting the same Fleet panel view as
// core/src/admin-fleet-router.ts. A durable root already names the bare gateway.
func enrichGatewaySummary(entry map[string]any, root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, users []platformstate.PlatformUserRecord, assignments []platformstate.GatewayAssignment, now int64, sleep ...*platformstate.GatewaySleepState) {
	var ss *platformstate.GatewaySleepState
	if len(sleep) > 0 {
		ss = sleep[0]
	}
	class, profile := "shared", "standard"
	if root.GatewayClass == "isolated" {
		class = "isolated"
	}
	if ptrStringValue(root.Profile) == "isolated" {
		profile = "isolated"
	}
	imageProfile := root.ImageProfile
	if imageProfile != "standard" && imageProfile != "isolated" {
		imageProfile = "standard"
		if class == "isolated" || root.GatewayClass == "" && profile == "isolated" {
			imageProfile = "isolated"
		}
	}
	entry["gatewayId"], entry["gateway"], entry["gatewayClass"] = root.GatewayID, root.GatewayID, class
	entry["imageProfile"], entry["profile"], entry["desiredStatus"] = imageProfile, profile, root.DesiredStatus
	entry["ownerId"], entry["addedBy"] = optionalText(ptrStringValue(root.OwnerUID)), nil
	if class == "shared" && root.CreatedBy != "" {
		entry["addedBy"] = "operator"
		if root.CreatedBy == "glm-controller-shared-pool-scaler" {
			entry["addedBy"] = "automation"
		}
	}
	entry["disposableRuntime"] = nil
	if a := root.Allocation; a != nil && a.Kind == "disposable-builder" && root.OwnerUID != nil && a.ClaimedByUID == *root.OwnerUID && a.Generation >= -(1<<53-1) && a.Generation <= 1<<53-1 {
		entry["disposableRuntime"] = map[string]any{"ownerUid": a.ClaimedByUID, "generation": a.Generation, "leaseId": a.LeaseID}
	}
	ss = gatewaySleepView(root, &rt, ss)
	status, tag, _, mounted := gatewayTelemetry(root, rt, now, ss)
	if list, ok := rt.Heartbeat["mountedCustomers"].([]string); ok {
		for _, slug := range list {
			mounted = append(mounted, slug)
		}
	}
	if status != "sleeping" && (root.DesiredStatus == "running" || root.DesiredStatus == "draining") {
		replicas, ok := parseJSONNumberInt64(rt.Helm["replicas"])
		if !ok {
			replicas, ok = parseJSONNumberInt64(rt.VMInstance["replicas"])
		}
		if ok && replicas == 0 {
			status = "booting"
			if root.DesiredStatus == "draining" {
				status = "draining"
			}
		}
	}
	entry["status"], entry["statusReason"] = status, summaryStatusReason(status, rt.Heartbeat["openclawProcess"])
	if ss != nil {
		entry["sleep"] = sleepSummaryView(ss)
	}
	entry["imageTag"], entry["version"] = tag, tag
	entry["openclawVersion"] = summaryOpenClawVersion(asString(rt.Heartbeat["openclawVersion"]), asString(rt.Helm["imageTag"]))
	entry["lastHeartbeatAt"], entry["heartbeatAgeMs"] = summaryTime(rt.Heartbeat["lastHeartbeatAt"], now)
	entry["startedAt"], entry["uptimeMs"] = summaryTime(rt.Heartbeat["startedAt"], now)
	entry["mountedUsers"], entry["mountedCount"] = mounted, len(mounted)
	summaryHandoffs(entry, root.GatewayID, assignments)
	entry["lastError"] = nil
	last := rt.LastError
	if last == nil {
		last, _ = rt.Heartbeat["lastError"].(map[string]any)
	}
	if last != nil {
		detail := fields(last, "slug", "message")
		detail["at"], _ = summaryTime(last["at"], now)
		entry["lastError"] = detail
	}
	entry["podReplacements"] = summaryReplacements(rt.PodReplacements, now)
	if d, ok := entry["podDiagnostics"].(kube.GatewayPodDiagnostics); ok && d.Pods == nil {
		d.Pods = []kube.GatewayPodDiagnostic{}
		entry["podDiagnostics"] = d
	} else if !ok {
		entry["podDiagnostics"] = nil
	}
	mode := "emptyDir"
	if ptrStringValue(rt.Runtime) == "gce-vm" {
		mode = "gce-vm-disk"
	}
	entry["storage"] = map[string]any{"mode": mode, "pvcName": nil, "size": nil, "storageClassName": nil, "accessModes": []string{}}
	diag, _ := entry["podDiagnostics"].(kube.GatewayPodDiagnostics)
	entry["sizing"], entry["reservation"] = summarySizing(root, rt, users, diag)
}

func rollupFleetStats(gateways []map[string]any) map[string]any {
	counts := map[string]any{"total": 0, "ready": 0, "unreachable": 0, "paused": 0}
	byTier := map[string]any{}
	running, healthy, assigned, mounted, monthly, onDemand := 0, 0, 0, 0, 0, 0
	for _, g := range gateways {
		if g["desiredStatus"] == "running" {
			running++
			if g["status"] == "ready" {
				healthy++
			}
		}
		count, _ := parseJSONNumberInt64(g["assignedCount"])
		assigned += int(count)
		if g["desiredStatus"] == "retired" {
			continue
		}
		counts["total"] = counts["total"].(int) + 1
		switch status := asString(g["status"]); status {
		case "ready", "paused", "unreachable":
			counts[status] = counts[status].(int) + 1
		case "sleeping":
			n, _ := counts["sleeping"].(int)
			counts["sleeping"] = n + 1
		}
		switch s := g["mountedUsers"].(type) {
		case []any:
			mounted += len(s)
		case []string:
			mounted += len(s)
		}
		sizing, _ := g["sizing"].(map[string]any)
		tier := asString(sizing["tier"])
		cost, _ := sizing["monthlyCostUsd"].(map[string]any)
		total, _ := parseJSONNumberInt64(cost["total"])
		base, _ := parseJSONNumberInt64(cost["onDemandTotal"])
		monthly += int(total)
		onDemand += int(base)
		sub, ok := byTier[tier].(map[string]any)
		if !ok {
			sub = map[string]any{"count": 0, "subtotalUsd": 0, "onDemandSubtotalUsd": 0, "spotCount": 0, "onDemandCount": 0}
			byTier[tier] = sub
		}
		sub["count"] = sub["count"].(int) + 1
		sub["subtotalUsd"] = sub["subtotalUsd"].(int) + int(total)
		sub["onDemandSubtotalUsd"] = sub["onDemandSubtotalUsd"].(int) + int(base)
		key := "onDemandCount"
		if reservation, _ := g["reservation"].(map[string]any); reservation["type"] == "spot" {
			key = "spotCount"
		}
		sub[key] = sub[key].(int) + 1
	}
	return map[string]any{
		"totalGateways": len(gateways), "running": running, "healthy": healthy, "assignedUsers": assigned,
		"gateways": counts, "usersMounted": mounted,
		"fleetCost": map[string]any{"monthlyUsd": monthly, "onDemandMonthlyUsd": onDemand, "savingsUsd": max(0, onDemand-monthly), "byTier": byTier},
	}
}

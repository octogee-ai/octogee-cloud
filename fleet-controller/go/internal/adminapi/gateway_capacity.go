package adminapi

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const maxLeaseGeneration = 1<<53 - 1

func disposableRetirementID(target map[string]any, uid, id string, generation any) string {
	if id == "" {
		return ""
	}
	if claim := asString(toMapViaJSON(target["retirementClaim"])["operationId"]); claim != "" {
		return claim
	}
	gen, ok := parseJSONNumberInt64(generation)
	if !ok || uid == "" || gen < 1 || gen > maxLeaseGeneration {
		return ""
	}
	return (leaseCommand{uid: uid, target: id, generation: int(gen)}).retirementID()
}

func disposableOperationIDs(gateways []map[string]any, users []platformstate.PlatformUserRecord) []string {
	ids := map[string]bool{}
	byID := make(map[string]map[string]any, len(gateways))
	for _, g := range gateways {
		id := asString(g["gatewayId"])
		byID[id] = g
		if g["desiredStatus"] == "retired" {
			if runtime := toMapViaJSON(g["disposableRuntime"]); runtime != nil {
				ids[disposableRetirementID(g, asString(runtime["ownerUid"]), id, runtime["generation"])] = true
			}
		}
	}
	for i := range users {
		lease := users[i].ActivationLease
		if lease == nil {
			continue
		}
		ids[asString(lease["activationOperationId"])] = true
		ids[asString(lease["returnOperationId"])] = true
		id := asString(lease["targetGatewayId"])
		ids[disposableRetirementID(byID[id], users[i].UID, id, lease["generation"])] = true
	}
	delete(ids, "")
	return slices.Sorted(maps.Keys(ids))
}

func disposableRetirementComplete(target map[string]any, cleanup platformstate.OperationRecord) bool {
	if cleanup.Status == "succeeded" {
		return true
	}
	if target == nil || target["desiredStatus"] != "retired" || cleanup.Status != "" {
		return false
	}
	hasRT, hasRTFlag := target["hasFleetRegistry"].(bool)
	if !hasRTFlag || hasRT {
		return false
	}
	if assigned, _ := parseJSONNumberInt64(target["assignedCount"]); assigned > 0 {
		return false
	}
	_, podCount := runtimePodSummary(target["podDiagnostics"])
	if pods, ok := parseJSONNumberInt64(podCount); ok && pods > 0 {
		return false
	}
	return true
}

// A retired gateway stays visible while its owner or cleanup receipt needs attention.
func disposableVisibleRetired(gateways, runtimes []map[string]any, operations []platformstate.OperationRecord) map[string]bool {
	opsByID := make(map[string]platformstate.OperationRecord, len(operations))
	for i := range operations {
		opsByID[operations[i].ID] = operations[i]
	}
	visible := map[string]bool{}
	for _, r := range runtimes {
		id := asString(r["targetGatewayId"])
		if id != "" && (r["lifecycle"] == "failed" || asString(r["cleanupOperationId"]) != "" && r["cleanupOperationStatus"] != "succeeded") {
			visible[id] = true
		}
	}
	for _, g := range gateways {
		if g["desiredStatus"] != "retired" {
			continue
		}
		id := asString(g["gatewayId"])
		runtime := toMapViaJSON(g["disposableRuntime"])
		if runtime == nil {
			continue
		}
		cleanupID := disposableRetirementID(g, asString(runtime["ownerUid"]), id, runtime["generation"])
		if !disposableRetirementComplete(g, opsByID[cleanupID]) {
			visible[id] = true
		}
	}
	return visible
}

func disposableTiers(gateways []map[string]any) (int, map[string]int) {
	tiers := map[string]int{}
	instances := 0
	for _, g := range gateways {
		if toMapViaJSON(g["disposableRuntime"]) == nil {
			continue
		}
		instances++
		if tier := asString(toMapViaJSON(g["sizing"])["tier"]); tier != "" {
			tiers[tier]++
		}
	}
	return instances, tiers
}

func runtimeText(v any) any {
	if s := asString(v); s != "" {
		return s
	}
	return nil
}

func runtimeTime(ms int64, ok bool) any {
	if !ok {
		return nil
	}
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func runtimeSteps(op platformstate.OperationRecord) []map[string]string {
	steps := make([]map[string]string, 0, len(op.Steps))
	for _, raw := range op.Steps {
		row := toMapViaJSON(raw)
		name, hasName := row["name"].(string)
		status, hasStatus := row["status"].(string)
		if hasName && hasStatus {
			steps = append(steps, map[string]string{"name": name, "status": status})
		}
	}
	return steps
}

func runtimePodSummary(diagnostics any) (any, any) {
	switch d := diagnostics.(type) {
	case kube.GatewayPodDiagnostics:
		return string(d.Status), d.TotalPods
	case map[string]any:
		return d["status"], d["totalPods"]
	}
	return nil, nil
}

var runtimeTimeField = map[string]string{
	"requested": "requestedAt", "provisioning": "provisionedAt", "activating": "activatingAt",
	"active": "activeAt", "returning": "returningAt", "retiring": "returningAt", "failed": "failedAt",
}

func disposableRuntimeView(u *platformstate.PlatformUserRecord, current string, target map[string]any, operations map[string]platformstate.OperationRecord, now int64) map[string]any {
	l := u.ActivationLease
	leaseID, hasLease := l["leaseId"].(string)
	generation, ok := parseJSONNumberInt64(l["generation"])
	if !hasLease || !ok || generation < -maxLeaseGeneration || generation > maxLeaseGeneration || u.OpenClaw.ManagedBy == "operator" {
		return nil
	}
	status := asString(l["status"])
	id := asString(l["targetGatewayId"])
	cleanupID := disposableRetirementID(target, u.UID, id, generation)
	cleanup := operations[cleanupID]
	retired := target["desiredStatus"] == "retired"
	failed := cleanup.Status == "failed"
	switch status {
	case "requested", "provisioning", "activating", "active", "returning":
	case "parked", "failed":
		retained := status == "parked" && !failed && target["desiredStatus"] == "paused"
		if target == nil || disposableRetirementComplete(target, cleanup) || retained {
			return nil
		}
	default:
		return nil
	}
	lifecycle := status
	if failed || status == "failed" {
		lifecycle = "failed"
	} else if retired || status == "parked" {
		lifecycle = "retiring"
	}
	phase, opID := "activation", asString(l["activationOperationId"])
	switch {
	case status == "failed":
		// Preserve the original activation failure alongside any cleanup failure.
	case retired:
		phase, opID = "retirement", cleanupID
	case lifecycle == "returning":
		phase, opID = "return", asString(l["returnOperationId"])
	case lifecycle == "active":
		phase = "runtime"
	}
	if !retired {
		cleanupID = ""
		cleanup = platformstate.OperationRecord{}
	}
	op := operations[opID]
	requested, hasRequest := parseJSONNumberInt64(l["requestedAt"])
	statusAt, hasStatus := parseJSONNumberInt64(l[runtimeTimeField[lifecycle]])
	if !hasStatus {
		statusAt, hasStatus = requested, hasRequest
	}
	var statusAge, wake any
	if hasStatus {
		statusAge = now - statusAt
	}
	stale := false
	if hasRequest {
		end := now
		switch status {
		case "active", "returning", "parked":
			if at, present := parseJSONNumberInt64(l["activeAt"]); present {
				end = at
			}
		case "failed":
			if at, present := parseJSONNumberInt64(l["failedAt"]); present {
				end = at
			}
		}
		age := max(int64(0), end-requested)
		wake = age
		stale = (status == "requested" || status == "provisioning" || status == "activating") && age > (10*time.Minute).Milliseconds()
	}
	podStatus, podCount := runtimePodSummary(target["podDiagnostics"])
	message := cmp.Or(ptrStringValue(op.Error), asString(toMapViaJSON(l["lastError"])["message"]))
	return map[string]any{
		"uid": u.UID, "userSlug": cmp.Or(asString(l["builderSlug"]), ptrStringValue(u.Slug), u.UID), "lifecycle": lifecycle, "phase": phase,
		"leaseId": leaseID, "generation": generation, "cause": runtimeText(l["cause"]),
		"currentGatewayId": runtimeText(current), "sourceGatewayId": runtimeText(l["sourceGatewayId"]), "targetGatewayId": runtimeText(id),
		"sizingTier": runtimeText(l["sizingTier"]), "requestedAt": runtimeTime(requested, hasRequest), "wakeDurationMs": wake,
		"statusAt": runtimeTime(statusAt, hasStatus), "statusAgeMs": statusAge, "stale": stale,
		"operationId": runtimeText(opID), "operationStatus": runtimeText(op.Status), "operationSteps": runtimeSteps(op),
		"cleanupOperationId": runtimeText(cleanupID), "cleanupOperationStatus": runtimeText(cleanup.Status), "cleanupOperationSteps": runtimeSteps(cleanup),
		"cleanupError": runtimeText(ptrStringValue(cleanup.Error)), "error": runtimeText(message),
		"terminationAvailable": id != "" && current != id && !retired && (status == "failed" || stale),
		"targetPodStatus":      podStatus, "targetPodCount": podCount,
	}
}

func disposableFleetView(gateways []map[string]any, users []platformstate.PlatformUserRecord, operations []platformstate.OperationRecord, now int64) ([]map[string]any, map[string]any) {
	byID := make(map[string]map[string]any, len(gateways))
	for _, g := range gateways {
		byID[asString(g["gatewayId"])] = g
	}
	ops := make(map[string]platformstate.OperationRecord, len(operations))
	for i := range operations {
		ops[operations[i].ID] = operations[i]
	}
	counts := map[string]int{"parked": 0}
	for status := range runtimeTimeField {
		counts[status] = 0
	}
	views := []map[string]any{}
	operators, stale := 0, 0
	var oldest any
	for i := range users {
		u := &users[i]
		if u.OpenClaw.ManagedBy == "operator" {
			operators++
		}
		current := ""
		if u.Gateway != nil {
			current = u.Gateway.GatewayID
		}
		if u.ActivationLease["status"] == "parked" {
			g := byID[current]
			member, explicit := g["sharedPoolMember"].(bool)
			if member || !explicit && g["gatewayClass"] == "shared" {
				counts["parked"]++
			}
		}
		view := disposableRuntimeView(u, current, byID[asString(u.ActivationLease["targetGatewayId"])], ops, now)
		if view == nil {
			continue
		}
		views = append(views, view)
		lifecycle := asString(view["lifecycle"])
		counts[lifecycle]++
		if view["stale"] == true {
			stale++
		}
		switch lifecycle {
		case "requested", "provisioning", "activating":
			if age, ok := view["wakeDurationMs"].(int64); ok && (oldest == nil || age > oldest.(int64)) {
				oldest = age
			}
		}
	}
	instances, tiers := disposableTiers(gateways)
	return views, map[string]any{
		"disposableInstances": instances, "stagedInstances": 0, "byTier": tiers, "parkedUsers": counts["parked"],
		"byLifecycle": counts, "failedUsers": counts["failed"], "staleActivations": stale,
		"oldestActivationAgeMs": oldest, "operatorParkedUsers": operators,
	}
}

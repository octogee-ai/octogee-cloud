package adminapi

import (
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"sort"
	"time"
)

func gatewayTelemetry(root platformstate.GatewayRoot, rt platformstate.FleetRegistryRecord, now int64) (string, any, any, []any) {
	heartbeat := rt.Heartbeat
	mounted, _ := heartbeat["mountedCustomers"].([]any)
	if mounted == nil {
		mounted = []any{}
	}
	tag := asString(heartbeat["version"])
	if tag == "" {
		tag = asString(rt.Helm["imageTag"])
	}
	if tag == "" {
		image, _ := rt.VMInstance["image"].(map[string]any)
		tag = asString(image["tag"])
	}
	at, ok := parseJSONNumberInt64(heartbeat["lastHeartbeatAt"])
	var last any
	if ok {
		last = time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
	}
	status := asString(heartbeat["status"])
	replicas, applied := parseJSONNumberInt64(rt.VMInstance["replicas"])
	switch {
	case root.DesiredStatus == "paused" || root.DesiredStatus == "retired":
		status = root.DesiredStatus
	case applied && replicas == 0:
		status = "booting"
	case ok && now-at > 180000:
		status = "unreachable"
	case status == "":
		status = "booting"
		if root.DesiredStatus == "draining" {
			status = "draining"
		}
	}
	return status, optionalText(tag), last, mounted
}
func optionalText(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func placementView(roots []platformstate.GatewayRoot, runtimes []platformstate.FleetRegistryRecord, users []platformstate.PlatformUserRecord, assignments []platformstate.GatewayAssignment, accounts []platformstate.UserAccountRecord, ops []platformstate.OperationRecord, cfg *platformstate.OrchestratorConfig, now time.Time) map[string]any {
	registry := map[string]platformstate.FleetRegistryRecord{}
	for _, r := range runtimes {
		registry[r.GatewayID] = r
	}
	defaultID := ""
	if cfg != nil {
		defaultID = ptrStringValue(cfg.DefaultGatewayID)
	}
	shared := []string{}

	mounted := map[string]string{}
	views := map[string]map[string]any{}
	gateways := []map[string]any{}
	for _, r := range roots {
		id := r.GatewayID

		if r.DesiredStatus == "retired" {
			continue
		}
		if r.GatewayClass == "shared" {
			shared = append(shared, id)
		}
		rt := registry[id]
		status, tag, _, slugs := gatewayTelemetry(r, rt, now.UnixMilli())
		for _, raw := range slugs {
			slug := asString(raw)
			if slug != "" && (mounted[slug] == "" || status == "ready") {
				mounted[slug] = id
			}
		}
		v := map[string]any{"gatewayId": id, "gatewayClass": r.GatewayClass, "status": status, "desiredStatus": r.DesiredStatus, "imageTag": tag, "openclawVersion": rt.Heartbeat["openclawVersion"], "assignableAsDefault": ReadyForPlacement(&r, &rt, now.UnixMilli()), "defaultTarget": id == defaultID, "assignedCount": 0, "mountedCount": 0, "driftCount": 0, "warnings": []any{}, "lastOperation": nil}
		views[id] = v
		gateways = append(gateways, v)
	}
	sort.Strings(shared)
	rosters := map[string][]platformstate.GatewayAssignment{}
	for _, a := range assignments {
		rosters[a.UID] = append(rosters[a.UID], a)
	}
	account := map[string]platformstate.UserAccountRecord{}
	for _, a := range accounts {
		account[a.UID] = a
	}
	latest := map[string]platformstate.OperationRecord{}
	for _, op := range ops {
		uid := ptrStringValue(op.InputUID)
		if uid == "" {
			uid = asString(op.Input["uid"])
		}
		if uid != "" && op.CreatedAt >= latest[uid].CreatedAt {
			latest[uid] = op
		}
	}
	summary := map[string]int{"healthy": 0, "in-flight": 0, "not-serving": 0, "assigned-not-mounted": 0, "pointer-drift": 0, "mounted-orphan": 0, "missing-gateway": 0}
	out := []map[string]any{}
	warnings := []map[string]any{}
	for _, u := range users {
		slug := ptrStringValue(u.Slug)
		assigned := ""
		if u.Gateway != nil {
			assigned = u.Gateway.GatewayID
		}
		rows := rosters[u.UID]
		if !u.Admitted && assigned == "" && len(rows) == 0 && mounted[slug] == "" {
			continue
		}
		var state, epoch, revision any
		for _, a := range rows {
			if revision == nil || a.GatewayID == assigned {
				state, epoch, revision = a.State, a.Epoch, a.GatewayID
			}
		}
		if id, ok := revision.(string); ok {
			assigned = id
		}
		observed := mounted[slug]
		target := assigned
		if target == "" {
			target = defaultID
		}
		l := u.ActivationLease
		if l["status"] == "active" || l["status"] == "activating" || l["status"] == "provisioning" {
			if id := asString(l["targetGatewayId"]); id != "" {
				target = id
			}
		}
		var operation any
		if op, ok := latest[u.UID]; ok {
			operation = map[string]any{"id": op.ID, "kind": op.Kind, "status": op.Status, "gatewayId": op.GatewayID, "inputUid": op.InputUID, "createdAt": op.CreatedAt, "startedAt": op.StartedAt, "completedAt": op.CompletedAt}
		}
		drift := "healthy"
		switch {
		case operation != nil:
			drift = "in-flight"
		case assigned != "" && views[assigned] == nil || target != "" && views[target] == nil:
			drift = "missing-gateway"
		case state != nil && state != "serving":
			drift = "not-serving"
		case assigned != "" && target != "" && assigned != target:
			drift = "pointer-drift"
		case observed != assigned:
			drift = "mounted-orphan"
			if observed == "" {
				drift = "assigned-not-mounted"
			}
		}
		summary[drift]++
		bump := func(id, field string) {
			if v := views[id]; v != nil {
				v[field] = v[field].(int) + 1
			}
		}
		bump(assigned, "assignedCount")
		bump(observed, "mountedCount")
		issues := []map[string]any{}
		if drift != "healthy" {
			for id := range map[string]bool{target: true, observed: true, assigned: true} {
				bump(id, "driftCount")
			}
			if drift != "in-flight" {
				issue := map[string]any{"uid": u.UID, "gatewayId": optionalText(assigned), "code": drift, "severity": "warning", "message": "User placement requires reconciliation"}
				warnings = append(warnings, issue)
				issues = append(issues, issue)
			}
		}
		out = append(out, map[string]any{"id": u.UID, "name": u.Slug, "username": account[u.UID].Name, "email": account[u.UID].Email, "assignedGatewayId": optionalText(assigned), "mountedGatewayId": optionalText(observed), "policyTargetGatewayId": optionalText(target), "rosterState": state, "rosterEpoch": epoch, "rosterRevisionId": revision, "provisioningStatus": optionalText(u.OpenClaw.Status), "latestOperation": operation, "driftState": drift, "warnings": issues})
	}
	return map[string]any{"config": map[string]any{"defaultGatewayId": optionalText(defaultID), "sharedGatewayIds": shared}, "gateways": gateways, "users": out, "driftSummary": summary, "warnings": warnings, "generatedAt": now.UTC().Format(time.RFC3339Nano)}
}

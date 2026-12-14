package edgeroutes

import "strings"

func validImportDoctor(result importMap) bool {
	if !importOneOf(result["outcome"], "unchanged", "migrated", "unsupported", "failed") {
		return false
	}
	if _, ok := result["doctorVersion"].(string); !ok {
		return false
	}
	for _, key := range []string{"changedPaths", "diagnostics"} {
		values, ok := result[key].([]any)
		if !ok {
			return false
		}
		for _, v := range values {
			if _, ok := v.(string); !ok {
				return false
			}
		}
	}
	if candidate, ok := result["repairedCandidate"]; ok && importObj(candidate) == nil {
		return false
	}
	return true
}

func planImportConfig(original, doctor, policy importMap) importMap {
	source := importObj(original["portableAgent"])
	portable := source
	inventory := importArray(original["configInventory"])
	safe := importOneOf(doctor["outcome"], "migrated", "unchanged")
	if repaired := importObj(doctor["repairedCandidate"]); repaired != nil && safe {
		candidate, adapted := importCandidate(repaired, importStr(source["sourceAgentId"]))
		rebuilt := importMap{"formatVersion": 1, "portableAgent": adapted, "configInventory": inventory, "doctorCandidate": candidate}
		if candidate == nil || validateImportArtifacts(rebuilt) != nil {
			doctor["outcome"] = "failed"
			safe = false
		} else {
			portable = adapted
		}
	}
	identity, patch := importMap{}, importMap{}
	decisions := []importMap{}
	seen := map[string]bool{}
	add := func(path, disposition, reason string) {
		decisions = append(decisions, importMap{"path": path, "disposition": disposition, "reason": reason})
		seen[path] = true
	}
	for _, k := range []string{"name", "persona", "emoji"} {
		v := portable[k]
		if v == nil {
			v = importObj(portable["identity"])[k]
		}
		if v != nil {
			identity[k] = v
			add("identity."+k, "apply", "portable identity field")
		}
	}
	outcome := "unchanged"
	for _, key := range importRuntimeFields {
		if value, ok := portable[key]; ok {
			if safe {
				patch[key] = value
				outcome = "applied"
				add(key, "apply", "validated by current OpenClaw doctor")
			} else {
				outcome = "safe_baseline"
				add(key, "manual_review", "current OpenClaw could not validate the source config")
			}
		}
	}
	heartbeat := importObj(source["heartbeat"])
	if heartbeat == nil {
		heartbeat = importObj(portable["heartbeat"])
	}
	if heartbeat != nil {
		if outcome == "unchanged" {
			outcome = "safe_baseline"
		}
		const review = "Legacy heartbeat settings belong to native Doctor and ordinary Automations; this workspace import does not transfer schedules. Recreate the schedule through the Octogee agent."
		for _, path := range []string{"every", "activeHours.start", "activeHours.end", "activeHours.timezone", "lightContext"} {
			value := any(heartbeat)
			for _, part := range strings.Split(path, ".") {
				value = importObj(value)[part]
			}
			if value != nil {
				add("heartbeat."+path, "manual_review", review)
			}
		}
	}
	preserve := policy["preserveConvergedContextFiles"] == true
	if preserve {
		add("skipBootstrap", "apply", "OpenClaw converges house-only context files")
	} else {
		add("skipBootstrap", "apply", "User-owned context files must not be recreated after import")
	}
	reauth := []string{}
	model := importObj(portable["requestedModel"])
	if model["primary"] != nil {
		add("model.primary", "reauth_then_apply", "model selection requires a new Octogee credential")
		reauth = append(reauth, "models")
	}
	if len(importArray(model["fallbacks"])) > 0 {
		add("model.fallbacks", "reauth_then_apply", "fallback models require new Octogee credentials")
	}
	var channels, github bool
	for _, raw := range inventory {
		item := importObj(raw)
		path := importStr(item["path"])
		channels = channels || strings.HasPrefix(path, "channels.")
		github = github || strings.Contains(strings.ToLower(path), "github")
		if seen[path] {
			continue
		}
		switch item["classification"] {
		case "customer":
			continue
		case "credential":
			add(path, "drop_platform", "credentials are never imported")
		case "unknown":
			add(path, "drop_unsupported", "field is not in the portable allowlist")
		default:
			add(path, "drop_platform", "field is owned by the source host or Octogee platform")
		}
	}
	if channels {
		reauth = append(reauth, "channels")
	}
	if github {
		reauth = append(reauth, "github")
	}
	return importMap{"analyzer": "octogee-policy-v1", "doctorOutcome": doctor["outcome"], "effectiveOutcome": outcome, "identity": identity, "workspaceRuntimePatch": importMap{"skipBootstrap": !preserve}, "runtimePatch": patch, "decisions": decisions, "reauth": reauth}
}

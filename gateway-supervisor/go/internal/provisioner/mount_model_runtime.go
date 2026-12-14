package provisioner

import (
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var (
	userOAuthProfileIDs      = []string{"openai:octogee-chatgpt", "openai-codex:default", "anthropic:claude-cli", "google:octogee-gemini"}
	userOAuthProviders       = []string{"claude-cli", "openai-codex", "google-plan"}
	brokerBaseURLEnvNames    = []string{"OPENROUTER_BASE_URL", "PLATFORM_OPENAI_BASE_URL", "PLATFORM_VERTEX_BASE_URL", "PLATFORM_META_BASE_URL"}
	platformCatalogModelRefs = func() map[string]bool {
		refs := map[string]bool{}
		for _, ref := range prebootconfig.PlatformModelRefs() {
			refs[ref] = true
		}
		return refs
	}()
)

func projectsUserModelRuntime(isolated bool, snap *BrokerUserSnapshot) bool {
	return !isolated && (!snap.BYOTActive || sharedUserOAuthCredential(snap))
}

func sharedUserOAuthCredential(snap *BrokerUserSnapshot) bool {
	provider, _ := asMap(snap.SystemConfig["byot"])["provider"].(string)
	return snap.BYOTActive && slices.Contains(userOAuthProviders, provider)
}

func userModelRuntimePatch(current any, slug, safeModelRef string, forceSafe bool, lookupEnv func(string) string, mountEntries map[string]any) map[string]any {
	config := asMap(current)
	agents := asMap(config["agents"])
	force := forceSafe || !userModelProvidersMatch(asMap(asMap(config["models"])["providers"]), lookupEnv)
	agentsPatch := map[string]any{}
	if defaults := defaultModelRuntimePatch(asMap(agents["defaults"]), safeModelRef, force); len(defaults) > 0 {
		agentsPatch["defaults"] = defaults
	}
	entries := asMap(agents["entries"])
	entriesPatch := map[string]any{}
	ids := make([]string, 0, len(entries)+len(mountEntries))
	for id := range entries {
		ids = append(ids, id)
	}
	for id := range mountEntries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		mounted, isMounted := mountEntries[id]
		if !sysconfig.AgentIDBelongsToSlug(id, slug) || (isMounted && mounted == nil) {
			continue
		}
		candidate := mergeConfigValue(sysconfig.CloneValue(entries[id]), mounted)
		if patch := ownedAgentModelRuntimePatch(asMap(candidate), safeModelRef, force); patch != nil {
			entriesPatch[id] = patch
		}
	}
	if len(entriesPatch) > 0 {
		agentsPatch["entries"] = entriesPatch
	}
	patch := map[string]any{}
	if len(agentsPatch) > 0 {
		patch["agents"] = agentsPatch
	}
	if profiles := oauthAuthProfileRemovals(asMap(asMap(config["auth"])["profiles"])); len(profiles) > 0 {
		patch["auth"] = map[string]any{"profiles": profiles}
	}
	removedProviders := map[string]any{}
	for provider := range asMap(asMap(config["models"])["providers"]) {
		if slices.Contains(userOAuthProviders, provider) {
			removedProviders[provider] = nil
		}
	}
	if len(removedProviders) > 0 {
		patch["models"] = map[string]any{"providers": removedProviders}
	}
	return patch
}

func defaultModelRuntimePatch(defaults map[string]any, safeModelRef string, forceSafe bool) map[string]any {
	patch := map[string]any{}
	if models, _ := catalogModelMapPatch(defaults["models"], safeModelRef); len(models) > 0 {
		patch["models"] = models
	}
	if model, ok := modelSelectionPatch(defaults, safeModelRef, forceSafe); ok {
		patch["model"] = model
	}
	if directAgentRuntime(defaults["agentRuntime"]) {
		patch["agentRuntime"] = nil
	}
	return patch
}

func ownedAgentModelRuntimePatch(entry map[string]any, safeModelRef string, forceSafe bool) map[string]any {
	models, modelsChanged := catalogModelMapPatch(entry["models"], "")
	direct := directAgentRuntime(entry["agentRuntime"])
	raw, hasModel := entry["model"]
	pin := (hasModel && catalogModelSelection(raw) == nil) || (forceSafe && !hasModel)
	if !pin && !direct && !modelsChanged {
		return nil
	}
	patch := map[string]any{}
	if model, ok := modelSelectionPatch(entry, safeModelRef, forceSafe); ok {
		patch["model"] = model
	}
	if len(models) > 0 {
		patch["models"] = models
	}
	if direct {
		patch["agentRuntime"] = nil
	}
	return patch
}

func modelSelectionPatch(owner map[string]any, safeModelRef string, forceSafe bool) (any, bool) {
	raw, hasModel := owner["model"]
	if !hasModel {
		if forceSafe {
			return map[string]any{"primary": safeModelRef, "fallbacks": []any{}}, true
		}
		return nil, false
	}
	normalized := catalogModelSelection(raw)
	if normalized == nil {
		return map[string]any{"primary": safeModelRef, "fallbacks": []any{}}, true
	}
	if sysconfig.JSONEqual(raw, normalized) {
		return nil, false
	}
	return normalized, true
}

func catalogModelSelection(raw any) map[string]any {
	if ref, ok := raw.(string); ok {
		if !platformCatalogModelRefs[ref] {
			return nil
		}
		return map[string]any{"primary": ref, "fallbacks": []any{}}
	}
	selection := asMap(raw)
	primary, _ := selection["primary"].(string)
	if selection == nil || !platformCatalogModelRefs[primary] {
		return nil
	}
	var refs []any
	switch fallbacks := selection["fallbacks"].(type) {
	case nil:
		if _, set := selection["fallbacks"]; set {
			return nil
		}
	case []any:
		refs = fallbacks
	case []string:
		for _, ref := range fallbacks {
			refs = append(refs, ref)
		}
	default:
		return nil
	}
	out := []any{}
	for _, raw := range refs {
		ref, ok := raw.(string)
		if !ok || !platformCatalogModelRefs[ref] {
			return nil
		}
		if ref != primary && !slices.Contains(out, any(ref)) {
			out = append(out, ref)
		}
	}
	return map[string]any{"primary": primary, "fallbacks": out}
}

func catalogModelMapPatch(raw any, ensureModelRef string) (map[string]any, bool) {
	current := asMap(raw)
	if current == nil && ensureModelRef == "" {
		return nil, false
	}
	expected := map[string]any{}
	for ref := range current {
		if platformCatalogModelRefs[ref] {
			expected[ref] = prebootconfig.CanonicalUserModelDefinition(ref)
		}
	}
	if ensureModelRef != "" {
		expected[ensureModelRef] = prebootconfig.CanonicalUserModelDefinition(ensureModelRef)
	}
	if current == nil {
		current = map[string]any{}
	}
	patch := exactObjectPatch(current, expected)
	return patch, len(patch) > 0
}

func exactObjectPatch(current, expected map[string]any) map[string]any {
	patch := map[string]any{}
	for key := range current {
		if _, kept := expected[key]; !kept {
			patch[key] = nil
		}
	}
	for key, want := range expected {
		have := current[key]
		if wantMap, ok := want.(map[string]any); ok {
			if haveMap, ok := have.(map[string]any); ok {
				if nested := exactObjectPatch(haveMap, wantMap); len(nested) > 0 {
					patch[key] = nested
				}
				continue
			}
		}
		if _, present := current[key]; !present || !sysconfig.JSONEqual(have, want) {
			patch[key] = sysconfig.CloneValue(want)
		}
	}
	return patch
}

func directAgentRuntime(raw any) bool {
	id, _ := asMap(raw)["id"].(string)
	return strings.TrimSpace(id) != "" && id != "openclaw"
}

func oauthAuthProfileRemovals(profiles map[string]any) map[string]any {
	removals := map[string]any{}
	for id, raw := range profiles {
		profile := asMap(raw)
		provider, _ := profile["provider"].(string)
		oauth := profile["type"] == "oauth" || profile["mode"] == "oauth"
		if slices.Contains(userOAuthProfileIDs, id) || provider == "claude-cli" || provider == "google-plan" ||
			((provider == "openai" || provider == "google") && oauth) {
			removals[id] = nil
		}
	}
	return removals
}

func userModelProvidersMatch(providers map[string]any, lookupEnv func(string) string) bool {
	env := map[string]string{}
	for _, name := range brokerBaseURLEnvNames {
		env[name] = lookupEnv(name)
	}
	expected := map[string]any{}
	if base := strings.TrimSpace(lookupEnv("ANTHROPIC_BASE_URL")); base != "" {
		expected["anthropic"] = map[string]any{"baseUrl": base}
	}
	for id, declaration := range sysconfig.PlatformBrokerProviderDeclarations(env) {
		if _, declared := providers[id]; declared {
			expected[id] = declaration
		}
	}
	if providers == nil {
		providers = map[string]any{}
	}
	return sysconfig.JSONEqual(providers, expected)
}

func mergeConfigValue(base, patch any) any {
	patchMap, ok := patch.(map[string]any)
	if !ok {
		if patch == nil {
			return base
		}
		return sysconfig.CloneValue(patch)
	}
	out := asMap(base)
	if out == nil {
		out = map[string]any{}
	}
	for key, value := range patchMap {
		if value == nil {
			delete(out, key)
			continue
		}
		out[key] = mergeConfigValue(out[key], value)
	}
	return out
}

func mergePatchInto(patch, extra map[string]any) {
	for key, value := range extra {
		if extraMap, ok := value.(map[string]any); ok {
			if existing, ok := patch[key].(map[string]any); ok && existing != nil {
				mergePatchInto(existing, extraMap)
				continue
			}
		}
		patch[key] = value
	}
}

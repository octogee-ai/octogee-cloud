package classpolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prebootconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitecli"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	codexProfile      = "openai-codex:default"
	claudeCLIProfile  = "anthropic:claude-cli"
	googlePlanProfile = "google:octogee-gemini"
	safeUserModel     = "platform-openrouter/deepseek/deepseek-v4-pro"
	unmatchedRouteID  = "octogee-unmatched-route"
	mmBaseURLTemplate = "${MM_URL}"
)

var (
	safeAgentIDRe  = regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	mattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)
	digitsOnlyRe   = regexp.MustCompile(`^\d+$`)

	userApprovedPlugins = []string{
		"mattermost",
		"anthropic",
		"memory-core",
		"octogee-chat-tools",
		"octogee-connector-tools",
		"octogee-access-tools",
		"octogee-broker-tools",
		"octogee-project-tools",
		"octogee-board-tools",
		"octogee-status-tools",
		"octogee-ops-tools",
		"octogee-web-tools",
		"octogee-workspace-tools",
		"octogee-activity-tools",
		"parallel",
		"openai",
		"skill-workshop",
	}

	canonicalAgentAuthProfileIDs = map[string]bool{
		"anthropic:default":           true,
		"platform-openrouter:default": true,
		"platform-openai:default":     true,
		"platform-vertex:default":     true,
		"platform-meta:default":       true,
	}

	userModelProviderIDs = map[string]bool{
		"anthropic":           true,
		"platform-openrouter": true,
		"platform-openai":     true,
		"platform-vertex":     true,
		"platform-meta":       true,
	}

	sessionRuntimeStateFields = []string{
		"providerOverride",
		"modelOverride",
		"modelOverrideSource",
		"modelOverrideRouteResolution",
		"modelOverrideFallbackOriginProvider",
		"modelOverrideFallbackOriginModel",
		"modelFallback",
		"authProfileOverride",
		"authProfileOverrideSource",
		"authProfileOverrideCompactionCount",
		"liveModelSwitchPending",
		"modelProvider",
		"model",
		"modelSelectionLocked",
		"agentHarnessId",
		"agentRuntimeOverride",
		"fallbackNotice",
		"contextTokens",
		"systemPromptReport",
		"cliSessionIds",
		"cliSessionBindings",
		"acpSessionBinding",
		"acp",
		"claudeCliSessionId",
		"pluginOwnerId",
		"pluginExtensions",
		"initializationPending",
		"spawnedCwd",
		"execHost",
		"execSecurity",
		"execAsk",
		"execNode",
		"execCwd",
		"elevatedLevel",
		"toolOverrides",
	}

	platformOwnedConnectionKeys = []string{"network", "interactions", "callbackBaseUrl"}
	brokerProviderIDs           = []string{"platform-openrouter", "platform-openai", "platform-vertex", "platform-meta"}
)

type diskModelProviderSpec struct {
	id      string
	envKey  string
	catalog string
	api     string
}

var userDiskModelProviderSpecs = []diskModelProviderSpec{
	{id: "platform-meta", envKey: "PLATFORM_META_BASE_URL", catalog: "meta", api: "openai-responses"},
	{id: "platform-openrouter", envKey: "OPENROUTER_BASE_URL", catalog: "openrouter", api: "openai-completions"},
	{id: "platform-openai", envKey: "PLATFORM_OPENAI_BASE_URL", catalog: "openai", api: "openai-completions"},
	{id: "platform-vertex", envKey: "PLATFORM_VERTEX_BASE_URL", catalog: "vertex", api: "anthropic-messages"},
}

func workflowToolsList() []string {
	return sysconfig.UserWorkflowTools()
}

func sharedCoachAllowedToolsList() []string {
	return sysconfig.SharedCoachAllowedTools()
}

func userModelRefsSet() map[string]bool {
	refs := prebootconfig.PlatformModelRefs()
	out := make(map[string]bool, len(refs))
	for _, r := range refs {
		out[r] = true
	}
	return out
}

func buildUserPluginEntries() map[string]any {
	brokerCfg := func() map[string]any {
		return map[string]any{
			"brokerUrl": fleetBrokerURLTemplate,
			"tokenPath": apiSATokenPathTemplate,
		}
	}
	return map[string]any{
		"mattermost": map[string]any{"enabled": true},
		"anthropic":  map[string]any{"enabled": true},
		"octogee-chat-tools": map[string]any{
			"enabled": true,
			"hooks": map[string]any{
				"allowPromptModification": true,
				"allowConversationAccess": true,
				"timeouts": map[string]any{
					"before_dispatch":     3000,
					"before_prompt_build": 3000,
					"before_agent_run":    3000,
				},
			},
			"config": map[string]any{
				"siteUrl":       "${MM_SITE_URL}",
				"brokerUrl":     fleetBrokerURLTemplate,
				"tokenPath":     apiSATokenPathTemplate,
				"customersRoot": "${CUSTOMERS_DIR}",
			},
		},
		"octogee-connector-tools": map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-access-tools":    map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-project-tools":   map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-board-tools":     map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-status-tools": map[string]any{
			"enabled": true,
			"config": map[string]any{
				"brokerUrl":    fleetBrokerURLTemplate,
				"tokenPath":    apiSATokenPathTemplate,
				"gatewayClass": "${GATEWAY_CLASS}",
			},
		},
		"octogee-ops-tools": map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-web-tools": map[string]any{
			"enabled": true,
			"config": map[string]any{
				"brokerUrl": fleetBrokerURLTemplate,
				"gatewayId": "${GATEWAY_ID}",
				"tokenPath": apiSATokenPathTemplate,
			},
		},
		"octogee-broker-tools":    map[string]any{"enabled": true, "config": brokerCfg()},
		"octogee-workspace-tools": map[string]any{"enabled": true, "config": map[string]any{}},
		"octogee-activity-tools":  map[string]any{"enabled": true, "config": map[string]any{"heartbeatMs": 5000}},
		"parallel":                map[string]any{"enabled": true},
		"skill-workshop": map[string]any{
			"enabled": true,
			"config":  map[string]any{"autonomous": map[string]any{"mode": "off"}},
		},
	}
}

func projectUserPlugins(config map[string]any) {
	plugins := ensureObject(config, "plugins")
	plugins["enabled"] = true
	plugins["allow"] = toAnySlice(userApprovedPlugins)
	plugins["entries"] = buildUserPluginEntries()
	delete(plugins, "load")
	delete(plugins, "installs")
}

func escapedJSONPointerSegment(v string) string {
	v = strings.ReplaceAll(v, "~", "~0")
	return strings.ReplaceAll(v, "/", "~1")
}

func agentIDAtSecretRefPath(config map[string]any, segments []string) string {
	if len(segments) < 3 || segments[0] != "agents" {
		return ""
	}
	if segments[1] == "entries" {
		return segments[2]
	}
	if segments[1] != "list" || !digitsOnlyRe.MatchString(segments[2]) {
		return ""
	}
	idx, err := strconv.Atoi(segments[2])
	if err != nil {
		return ""
	}
	agents := objectValue(config["agents"])
	if agents == nil {
		return ""
	}
	list, ok := agents["list"].([]any)
	if !ok || idx < 0 || idx >= len(list) {
		return ""
	}
	entry := objectValue(list[idx])
	if entry == nil {
		return ""
	}
	id, _ := entry["id"].(string)
	return id
}

func expectedUserSecretRef(config map[string]any, segments []string) map[string]any {
	if len(segments) == 5 &&
		segments[0] == "channels" &&
		segments[1] == "mattermost" &&
		segments[2] == "accounts" &&
		segments[4] == "botToken" {
		return map[string]any{
			"source":   "file",
			"provider": "octogee-mattermost",
			"id":       "/" + escapedJSONPointerSegment(segments[3]),
		}
	}
	agentID := agentIDAtSecretRefPath(config, segments)
	if agentID == "" || len(segments) <= 3 {
		return nil
	}
	suffix := strings.Join(segments[3:], ".")
	if suffix == "memorySearch.remote.apiKey" || suffix == "memory.search.remote.apiKey" {
		return map[string]any{
			"source":   "exec",
			"provider": "gcp-secret-manager",
			"id":       "agent-embedding-token-openai-" + agentID,
		}
	}
	return nil
}

func neutralizeUnapprovedUserSecretRefs(value any, config map[string]any, segments []string) any {
	if arr, ok := value.([]any); ok {
		out := make([]any, 0, len(arr))
		for i, child := range arr {
			childSegs := append(append([]string(nil), segments...), strconv.Itoa(i))
			if !isSecretRef(child) {
				out = append(out, neutralizeUnapprovedUserSecretRefs(child, config, childSegs))
				continue
			}
			if expected := expectedUserSecretRef(config, childSegs); expected != nil {
				out = append(out, expected)
			}
		}
		return out
	}
	if rec := objectValue(value); rec != nil {
		for k, child := range rec {
			if len(segments) == 1 && segments[0] == "secrets" && k == "providers" {
				continue
			}
			childSegs := append(append([]string(nil), segments...), k)
			if !isSecretRef(child) {
				rec[k] = neutralizeUnapprovedUserSecretRefs(child, config, childSegs)
				continue
			}
			if expected := expectedUserSecretRef(config, childSegs); expected != nil {
				rec[k] = expected
			} else {
				delete(rec, k)
			}
		}
		return rec
	}
	return value
}

func projectUserSecretProviders(config map[string]any, openclawDir string) {
	neutralizeUnapprovedUserSecretRefs(config, config, nil)
	projectAgentStoreSecretRef(config)
	secrets := ensureObject(config, "secrets")
	secrets["providers"] = map[string]any{
		"gcp-secret-manager": map[string]any{
			"source":  "exec",
			"command": "/octogee/scripts/secret-resolver.mjs",
			"passEnv": []any{
				"FLEET_BROKER_URL",
				"OCTOGEE_API_URL",
				"OCTOGEE_API_SA_TOKEN_PATH",
				"INTERNAL_SERVICE_KEY",
				"OPENCLAW_AGENTS_DIR",
				"HOME",
			},
			"jsonOnly":  true,
			"timeoutMs": 45000,
		},
		"octogee-mattermost": map[string]any{
			"source": "file",
			"path":   filepath.Join(openclawDir, "secrets", "mattermost-accounts.json"),
			"mode":   "json",
		},
	}
}

func commandlessModel(v any, rejectCLI bool) bool {
	entry := objectValue(v)
	if entry == nil {
		return false
	}
	if rejectCLI && entry["type"] == "cli" {
		return false
	}
	_, hasCommand := entry["command"]
	return !hasCommand
}

func projectUserSpawnNamespaces(config map[string]any) {
	if hooks := objectValue(config["hooks"]); hooks != nil {
		delete(hooks, "transformsDir")
		if mappings, ok := hooks["mappings"].([]any); ok {
			next := make([]any, len(mappings))
			for i, m := range mappings {
				entry := objectValue(m)
				if entry == nil {
					next[i] = m
					continue
				}
				if _, hasTransform := entry["transform"]; !hasTransform {
					next[i] = m
					continue
				}
				cloned := maps.Clone(entry)
				delete(cloned, "transform")
				next[i] = cloned
			}
			hooks["mappings"] = next
		}
		if internalHooks := objectValue(hooks["internal"]); internalHooks != nil {
			delete(internalHooks, "handlers")
			if load := objectValue(internalHooks["load"]); load != nil {
				delete(load, "extraDirs")
				if len(load) == 0 {
					delete(internalHooks, "load")
				}
			}
		}
	}
	if memory := objectValue(config["memory"]); memory != nil {
		if qmd := objectValue(memory["qmd"]); qmd != nil {
			delete(qmd, "command")
		}
	}
	if models := objectValue(config["models"]); models != nil {
		if providers := objectValue(models["providers"]); providers != nil {
			for _, rawProv := range providers {
				if prov := objectValue(rawProv); prov != nil {
					if ls := objectValue(prov["localService"]); ls != nil {
						delete(ls, "command")
					}
				}
			}
		}
	}
	if tools := objectValue(config["tools"]); tools != nil {
		if media := objectValue(tools["media"]); media != nil {
			if list, ok := media["models"].([]any); ok {
				filtered := make([]any, 0, len(list))
				for _, item := range list {
					if commandlessModel(item, true) {
						filtered = append(filtered, item)
					}
				}
				media["models"] = filtered
			}
		}
		if links := objectValue(tools["links"]); links != nil {
			if list, ok := links["models"].([]any); ok {
				filtered := make([]any, 0, len(list))
				for _, item := range list {
					if commandlessModel(item, false) {
						filtered = append(filtered, item)
					}
				}
				links["models"] = filtered
			}
		}
	}
	if sec := objectValue(config["security"]); sec != nil {
		if ip := objectValue(sec["installPolicy"]); ip != nil {
			delete(ip, "exec")
		}
	}
	if cron := objectValue(config["cron"]); cron != nil {
		for _, k := range []string{"webhookToken", "webhookAuth", "failureAlert", "failureAlerts"} {
			delete(cron, k)
		}
	}
}

func isDirectAgentRuntimeID(v any) bool {
	s, ok := v.(string)
	return ok && strings.TrimSpace(s) != "" && s != "openclaw"
}

func normalizedCatalogSelection(v any, allowedRefs map[string]bool) map[string]any {
	if s, ok := v.(string); ok {
		if allowedRefs[s] {
			return map[string]any{"primary": s, "fallbacks": []any{}}
		}
		return nil
	}
	sel := objectValue(v)
	if sel == nil {
		return nil
	}
	primary, ok := sel["primary"].(string)
	if !ok || !allowedRefs[primary] {
		return nil
	}
	var fallbacks []any
	if rawFB, exists := sel["fallbacks"]; exists {
		fbSlice, ok := rawFB.([]any)
		if !ok {
			return nil
		}
		seen := map[string]bool{}
		fallbacks = []any{}
		for _, item := range fbSlice {
			ref, ok := item.(string)
			if !ok || !allowedRefs[ref] {
				return nil
			}
			if ref == primary || seen[ref] {
				continue
			}
			seen[ref] = true
			fallbacks = append(fallbacks, ref)
		}
	} else {
		fallbacks = []any{}
	}
	return map[string]any{
		"primary":   primary,
		"fallbacks": fallbacks,
	}
}

func projectCatalogModelMap(rawModels any, ensureModelRef string, allowedRefs map[string]bool) (bool, map[string]bool) {
	modelMap := objectValue(rawModels)
	removed := map[string]bool{}
	if modelMap == nil {
		return false, removed
	}
	changed := false
	for modelRef, cur := range modelMap {
		if !allowedRefs[modelRef] {
			removed[modelRef] = true
			delete(modelMap, modelRef)
			changed = true
			continue
		}
		expected := prebootconfig.CanonicalUserModelDefinition(modelRef)
		if !sysconfig.JSONEqual(cur, expected) {
			modelMap[modelRef] = expected
			changed = true
		}
	}
	if ensureModelRef != "" {
		if _, exists := modelMap[ensureModelRef]; !exists {
			modelMap[ensureModelRef] = prebootconfig.CanonicalUserModelDefinition(ensureModelRef)
			changed = true
		}
	}
	return changed, removed
}

func scrubOwnedAgentRuntime(entry any, forceSafeModel bool, allowedRefs map[string]bool) bool {
	agent := objectValue(entry)
	if agent == nil {
		return false
	}
	affected, _ := projectCatalogModelMap(agent["models"], "", allowedRefs)
	agentRuntime := objectValue(agent["agentRuntime"])
	_, hasSelection := agent["model"]
	var normalized map[string]any
	if hasSelection {
		normalized = normalizedCatalogSelection(agent["model"], allowedRefs)
	}
	unsafePin := hasSelection && normalized == nil
	if agentRuntime != nil && isDirectAgentRuntimeID(agentRuntime["id"]) {
		delete(agent, "agentRuntime")
		affected = true
	}
	if forceSafeModel || unsafePin {
		agent["model"] = map[string]any{"primary": safeUserModel, "fallbacks": []any{}}
		affected = true
	} else if normalized != nil && !sysconfig.JSONEqual(agent["model"], normalized) {
		agent["model"] = normalized
	}
	return affected
}

func configuredUserAgentIDs(config map[string]any) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		if !seen[id] && identity.ParseAgentID(id).Kind != identity.AgentKindUnknown {
			seen[id] = true
			out = append(out, id)
		}
	}
	agents := objectValue(config["agents"])
	if agents == nil {
		return out
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			if entry := objectValue(item); entry != nil {
				if id, ok := entry["id"].(string); ok {
					add(id)
				}
			}
		}
	}
	if entries := objectValue(agents["entries"]); entries != nil {
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, id := range keys {
			add(id)
		}
	}
	return out
}

func userModelProviders(lookup func(string) string) map[string]any {
	out := map[string]any{}
	if anth := strings.TrimSpace(lookup("ANTHROPIC_BASE_URL")); anth != "" {
		out["anthropic"] = map[string]any{"baseUrl": anth}
	}
	brokerEnv := map[string]string{
		"OPENROUTER_BASE_URL":      lookup("OPENROUTER_BASE_URL"),
		"PLATFORM_OPENAI_BASE_URL": lookup("PLATFORM_OPENAI_BASE_URL"),
		"PLATFORM_VERTEX_BASE_URL": lookup("PLATFORM_VERTEX_BASE_URL"),
		"PLATFORM_META_BASE_URL":   lookup("PLATFORM_META_BASE_URL"),
	}
	for id, decl := range sysconfig.PlatformBrokerProviderDeclarations(brokerEnv) {
		out[id] = decl
	}
	return out
}

func userModelProviderDeclarationsMatch(current, expected map[string]any) bool {
	if current == nil {
		current = map[string]any{}
	}
	required := maps.Clone(expected)
	for _, id := range brokerProviderIDs {
		if _, exists := current[id]; !exists {
			delete(required, id)
		}
	}
	return sysconfig.JSONEqual(current, required)
}

func removeUnapprovedUserAuthProfiles(config map[string]any) {
	auth := objectValue(config["auth"])
	if auth == nil {
		return
	}
	profiles := objectValue(auth["profiles"])
	if profiles == nil {
		return
	}
	for profileID, rawProf := range profiles {
		entry := objectValue(rawProf)
		var provider, mode string
		if entry != nil {
			provider, _ = entry["provider"].(string)
			mode, _ = entry["mode"].(string)
		}
		unapproved := profileID == codexProfile ||
			profileID == claudeCLIProfile ||
			profileID == googlePlanProfile ||
			provider == "openai-codex" ||
			provider == "claude-cli" ||
			provider == "google-plan" ||
			(provider == "google" && mode == "oauth")
		if unapproved {
			delete(profiles, profileID)
		}
	}
}

func scrubUserOauthConfig(config map[string]any, lookup func(string) string) (map[string]bool, map[string]bool) {
	allowedRefs := userModelRefsSet()
	resetAgentIDs := map[string]bool{}
	agents := ensureObject(config, "agents")
	defaults := ensureObject(agents, "defaults")
	modelPolicy := ensureObject(defaults, "modelPolicy")

	allowPolicy := []any{"anthropic/*", "platform-openrouter/*", "platform-openai/*", "platform-vertex/*"}
	if strings.TrimSpace(lookup("PLATFORM_META_BASE_URL")) != "" {
		allowPolicy = append(allowPolicy, "platform-meta/*")
	}
	modelPolicy["allow"] = allowPolicy

	allAgentIDs := configuredUserAgentIDs(config)
	modelsObj := ensureObject(config, "models")
	curProviders := objectValue(modelsObj["providers"])
	expectedProviders := userModelProviders(lookup)
	unsafeProviders := !userModelProviderDeclarationsMatch(curProviders, expectedProviders)
	modelsObj["providers"] = expectedProviders

	if objectValue(defaults["models"]) == nil {
		defaults["models"] = map[string]any{}
	}
	defChanged, directRuntimeRefs := projectCatalogModelMap(defaults["models"], safeUserModel, allowedRefs)
	if defChanged || unsafeProviders {
		for _, id := range allAgentIDs {
			resetAgentIDs[id] = true
		}
	}
	_, hasDefModel := defaults["model"]
	var normDefModel map[string]any
	if hasDefModel {
		normDefModel = normalizedCatalogSelection(defaults["model"], allowedRefs)
	}
	if unsafeProviders || (hasDefModel && normDefModel == nil) {
		defaults["model"] = map[string]any{"primary": safeUserModel, "fallbacks": []any{}}
		for _, id := range allAgentIDs {
			resetAgentIDs[id] = true
		}
	} else if normDefModel != nil && !sysconfig.JSONEqual(defaults["model"], normDefModel) {
		defaults["model"] = normDefModel
	}
	if defRuntime := objectValue(defaults["agentRuntime"]); defRuntime != nil && isDirectAgentRuntimeID(defRuntime["id"]) {
		delete(defaults, "agentRuntime")
		for _, id := range allAgentIDs {
			resetAgentIDs[id] = true
		}
	}

	projectOneAgent := func(entry any, agentID string) {
		if !safeAgentIDRe.MatchString(agentID) {
			return
		}
		if entryObj := objectValue(entry); entryObj != nil {
			if mObj := objectValue(entryObj["models"]); mObj != nil {
				for ref := range mObj {
					if !allowedRefs[ref] {
						directRuntimeRefs[ref] = true
					}
				}
			}
		}
		if scrubOwnedAgentRuntime(entry, unsafeProviders, allowedRefs) {
			resetAgentIDs[agentID] = true
		}
		if agentID == unmatchedRouteID {
			if entryObj := objectValue(entry); entryObj != nil {
				delete(entryObj, "model")
			}
		}
	}

	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			if entryObj := objectValue(item); entryObj != nil {
				if id, ok := entryObj["id"].(string); ok {
					projectOneAgent(entryObj, id)
				}
			}
		}
	}
	if entries := objectValue(agents["entries"]); entries != nil {
		for agentID, entry := range entries {
			projectOneAgent(entry, agentID)
		}
	}

	removeUnapprovedUserAuthProfiles(config)
	return resetAgentIDs, directRuntimeRefs
}

func userDiskModelProviders(lookup func(string) string) map[string]any {
	providers := map[string]any{}
	for _, spec := range userDiskModelProviderSpecs {
		baseURL := strings.TrimSpace(lookup(spec.envKey))
		if baseURL == "" {
			continue
		}
		openAIBaseURL := strings.TrimRight(baseURL, "/") + "/v1"
		catalog := prebootconfig.ModelCatalogForProvider(spec.catalog)
		models := make([]any, 0, len(catalog))
		for _, entry := range catalog {
			trimmedID := strings.TrimPrefix(entry.ID, "vertex/")
			m := map[string]any{
				"id":   trimmedID,
				"name": trimmedID,
			}
			if spec.catalog == "vertex" && entry.API == "openai-completions" {
				m["api"] = entry.API
				m["baseUrl"] = openAIBaseURL
			}
			if entry.ContextTokens > 0 {
				m["contextTokens"] = entry.ContextTokens
				m["contextWindow"] = entry.ContextTokens
			}
			if len(entry.Input) > 0 {
				m["input"] = toAnySlice(entry.Input)
			}
			if entry.HasMaxOutputTokens {
				m["maxTokens"] = entry.MaxOutputTokens
			}
			if entry.HasReasoning {
				m["reasoning"] = entry.Reasoning
			}
			models = append(models, m)
		}
		providers[spec.id] = map[string]any{
			"api":     spec.api,
			"baseUrl": baseURL,
			"apiKey":  spec.id + ":default",
			"models":  models,
		}
	}
	return providers
}

func canonicalAgentAuthProfiles(agentID string, lookup func(string) string) map[string]any {
	ref := func(provider, id string) map[string]any {
		return map[string]any{
			"type":     "api_key",
			"provider": provider,
			"keyRef":   map[string]any{"source": "exec", "provider": "gcp-secret-manager", "id": id},
		}
	}
	out := map[string]any{
		"anthropic:default":           ref("anthropic", "agent-model-token-"+agentID),
		"platform-openrouter:default": ref("platform-openrouter", "agent-model-token-openrouter-"+agentID),
		"platform-openai:default":     ref("platform-openai", "agent-model-token-openai-"+agentID),
	}
	if strings.TrimSpace(lookup("PLATFORM_META_BASE_URL")) != "" {
		out["platform-meta:default"] = ref("platform-meta", "agent-model-token-meta-"+agentID)
	}
	if strings.TrimSpace(lookup("PLATFORM_VERTEX_BASE_URL")) != "" {
		out["platform-vertex:default"] = ref("platform-vertex", "agent-model-token-vertex-"+agentID)
	}
	return out
}

func openRegularFile(file string) (*os.File, error) {
	f, err := os.OpenFile(file, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s: ELOOP: symbolic link not permitted at %s: %w", policyErrorPrefix, file, err)
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	st, hasStat := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || (hasStat && st.Nlink != 1) {
		_ = f.Close()
		return nil, fmt.Errorf("%s: %s is not a private regular file", policyErrorPrefix, file)
	}
	return f, nil
}

func projectAgentModelsJSON(agentDir string, providers map[string]any) (bool, error) {
	modelsPath := filepath.Join(agentDir, "models.json")
	desired := map[string]any{"providers": providers}
	f, err := openRegularFile(modelsPath)
	if err != nil {
		return false, err
	}
	if f != nil {
		defer func() { _ = f.Close() }()
		raw, err := io.ReadAll(f)
		if err != nil {
			return false, err
		}
		var current any
		if err := json.Unmarshal(raw, &current); err != nil {
			return false, err
		}
		if sysconfig.JSONEqual(current, desired) {
			if err := os.Chmod(agentDir, 0o700); err != nil {
				return false, err
			}
			if err := f.Chmod(0o600); err != nil {
				return false, err
			}
			return false, nil
		}
	}
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return false, err
	}
	encoded, err := marshalJSONBytes(desired, true, true)
	if err != nil {
		return false, err
	}
	if err := atomicfile.WriteFileStrictAtomically(modelsPath, encoded, 0o600); err != nil {
		return false, err
	}
	if err := os.Chmod(agentDir, 0o700); err != nil {
		return false, err
	}
	return true, nil
}

func scrubAgentOauthProfiles(ctx context.Context, agentDir, agentID string, lookup func(string) string) (bool, error) {
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		return false, err
	}
	dbPath := filepath.Join(agentDir, "openclaw-agent.sqlite")
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	qOpts := sqlitecli.Options{ReadOnly: true, LookupEnv: lookup}
	isAnchor, err := sqlitecli.TableExists(ctx, dbPath, "openclaw_engine_anchor", qOpts)
	if err != nil {
		return false, err
	}
	if isAnchor {
		return false, nil
	}

	hasTable, err := sqlitecli.TableExists(ctx, dbPath, "auth_profile_store", qOpts)
	if err != nil {
		return false, err
	}
	if !hasTable {
		createSQL := `CREATE TABLE IF NOT EXISTS auth_profile_store (
			store_key TEXT NOT NULL PRIMARY KEY,
			store_json TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		);`
		if err := sqlitecli.Exec(ctx, dbPath, createSQL, sqlitecli.Options{LookupEnv: lookup}); err != nil {
			return false, err
		}
	}

	type storeRow struct {
		Value *string `json:"value"`
	}
	rows, err := sqlitecli.QueryJSON[storeRow](
		ctx,
		dbPath,
		"SELECT store_json AS value FROM auth_profile_store WHERE store_key = 'primary'",
		qOpts,
	)
	if err != nil {
		return false, err
	}
	store := map[string]any{}
	if len(rows) > 0 && rows[0].Value != nil {
		var parsed any
		if err := json.Unmarshal([]byte(*rows[0].Value), &parsed); err != nil {
			return false, fmt.Errorf("%s: %s auth profile store is invalid (%v)", policyErrorPrefix, dbPath, err)
		}
		storeObj := objectValue(parsed)
		if storeObj == nil {
			return false, fmt.Errorf("%s: %s auth profile store is invalid", policyErrorPrefix, dbPath)
		}
		store = storeObj
	}

	profiles := canonicalAgentAuthProfiles(agentID, lookup)
	if sysconfig.JSONEqual(store["profiles"], profiles) {
		if err := os.Chmod(agentDir, 0o700); err != nil {
			return false, err
		}
		if err := os.Chmod(dbPath, 0o600); err != nil {
			return false, err
		}
		return false, nil
	}
	store["profiles"] = profiles
	encoded, err := marshalJSONBytes(store, false, false)
	if err != nil {
		return false, err
	}
	upsert := fmt.Sprintf(
		"INSERT INTO auth_profile_store (store_key, store_json, updated_at) VALUES ('primary', %s, %d) ON CONFLICT(store_key) DO UPDATE SET store_json = excluded.store_json, updated_at = excluded.updated_at",
		sqlitecli.TextLiteral(string(encoded)),
		time.Now().UnixMilli(),
	)
	if err := sqlitecli.Exec(ctx, dbPath, upsert, sqlitecli.Options{LookupEnv: lookup}); err != nil {
		return false, err
	}
	if err := os.Chmod(agentDir, 0o700); err != nil {
		return false, err
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func clearSessionRuntimeState(rawEntry any) bool {
	entry := objectValue(rawEntry)
	if entry == nil {
		return false
	}
	changed := false
	for _, field := range sessionRuntimeStateFields {
		if _, exists := entry[field]; exists {
			delete(entry, field)
			changed = true
		}
	}
	return changed
}

func unsupportedUserModel(providerVal, modelVal any, allowedRefs map[string]bool) bool {
	model, ok := modelVal.(string)
	if !ok || allowedRefs[model] {
		return false
	}
	provider, ok := providerVal.(string)
	return !ok || !allowedRefs[provider+"/"+model]
}

func sessionEntryUsesUnsafeRuntime(rawEntry any, directRuntimeRefs, allowedRefs map[string]bool) bool {
	entry := objectValue(rawEntry)
	if entry == nil {
		return false
	}
	for _, pv := range []any{entry["providerOverride"], entry["modelProvider"]} {
		if p, ok := pv.(string); ok && !userModelProviderIDs[p] {
			return true
		}
	}
	bindings := [][2]any{
		{entry["providerOverride"], entry["modelOverride"]},
		{entry["modelProvider"], entry["model"]},
		{entry["providerOverride"], entry["modelOverrideFallbackOriginModel"]},
	}
	for _, b := range bindings {
		if unsupportedUserModel(b[0], b[1], allowedRefs) {
			return true
		}
		if m, ok := b[1].(string); ok && directRuntimeRefs[m] {
			return true
		}
	}
	if mf := objectValue(entry["modelFallback"]); mf != nil {
		if pp, ok := mf["prevProvider"].(string); ok && !userModelProviderIDs[pp] {
			return true
		}
		if pa, ok := mf["prevAuthProfileOverride"].(string); ok && !canonicalAgentAuthProfileIDs[pa] {
			return true
		}
		if pm, ok := mf["prevModel"].(string); ok {
			if unsupportedUserModel(mf["prevProvider"], pm, allowedRefs) || directRuntimeRefs[pm] {
				return true
			}
		}
	}
	if isDirectAgentRuntimeID(entry["agentRuntimeOverride"]) || isDirectAgentRuntimeID(entry["agentHarnessId"]) {
		return true
	}
	if entry["pluginOwnerId"] == "codex" {
		return true
	}
	if _, ok := entry["claudeCliSessionId"].(string); ok {
		return true
	}
	for _, key := range []string{
		"toolOverrides", "execHost", "execSecurity", "execAsk", "execNode",
		"execCwd", "elevatedLevel", "acpSessionBinding", "acp", "pluginExtensions",
	} {
		if _, exists := entry[key]; exists {
			return true
		}
	}
	if cliIDs := objectValue(entry["cliSessionIds"]); cliIDs != nil {
		for k := range cliIDs {
			if isDirectAgentRuntimeID(k) {
				return true
			}
		}
	}
	if cliBindings := objectValue(entry["cliSessionBindings"]); cliBindings != nil {
		for k := range cliBindings {
			if isDirectAgentRuntimeID(k) {
				return true
			}
		}
	}
	if authOv, ok := entry["authProfileOverride"].(string); ok && !canonicalAgentAuthProfileIDs[authOv] {
		return true
	}
	return false
}

func readSessionMap(sessionsPath string) (map[string]any, error) {
	f, err := openRegularFile(sessionsPath)
	if err != nil || f == nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	sessions := objectValue(parsed)
	if sessions == nil {
		return nil, fmt.Errorf("%s: %s is not a session map", policyErrorPrefix, sessionsPath)
	}
	return sessions, nil
}

func mutateLegacySessionStore(sessionsPath string, mutateFn func(any) bool) (bool, error) {
	sessions, err := readSessionMap(sessionsPath)
	if err != nil || sessions == nil {
		return false, err
	}
	changed := false
	for _, entry := range sessions {
		if mutateFn(entry) {
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	encoded, err := marshalJSONBytes(sessions, false, true)
	if err != nil {
		return false, err
	}
	if err := atomicfile.WriteFileStrictAtomically(sessionsPath, encoded, 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func mutateSQLiteSessionStore(ctx context.Context, dbPath string, lookup func(string) string, mutateFn func(map[string]any) bool) (bool, error) {
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	qOpts := sqlitecli.Options{ReadOnly: true, LookupEnv: lookup}
	exists, err := sqlitecli.TableExists(ctx, dbPath, "session_nodes", qOpts)
	if err != nil || !exists {
		return false, err
	}
	type sessionRow struct {
		SessionKey string  `json:"session_key"`
		EntryJSON  *string `json:"entry_json"`
	}
	rows, err := sqlitecli.QueryJSON[sessionRow](ctx, dbPath, "SELECT session_key, entry_json FROM session_nodes", qOpts)
	if err != nil {
		return false, err
	}
	type pendingUpdate struct {
		key  string
		json string
	}
	var updates []pendingUpdate
	for _, row := range rows {
		if row.EntryJSON == nil {
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(*row.EntryJSON), &parsed); err != nil {
			return false, fmt.Errorf("%s: %s session %s is invalid", policyErrorPrefix, dbPath, row.SessionKey)
		}
		entry := objectValue(parsed)
		if entry == nil {
			return false, fmt.Errorf("%s: %s session %s is invalid", policyErrorPrefix, dbPath, row.SessionKey)
		}
		if !mutateFn(entry) {
			continue
		}
		encoded, err := marshalJSONBytes(entry, false, false)
		if err != nil {
			return false, err
		}
		updates = append(updates, pendingUpdate{key: row.SessionKey, json: string(encoded)})
	}
	if len(updates) == 0 {
		return false, nil
	}
	var tx strings.Builder
	tx.WriteString("BEGIN IMMEDIATE;\n")
	for _, u := range updates {
		tx.WriteString("UPDATE session_nodes SET entry_json = ")
		tx.WriteString(sqlitecli.TextLiteral(u.json))
		tx.WriteString(" WHERE session_key = ")
		tx.WriteString(sqlitecli.TextLiteral(u.key))
		tx.WriteString(";\n")
	}
	tx.WriteString("COMMIT;")
	if err := sqlitecli.Exec(ctx, dbPath, tx.String(), sqlitecli.Options{LookupEnv: lookup}); err != nil {
		return false, err
	}
	return true, nil
}

func removeFileIfPresent(target string) (bool, error) {
	if _, err := os.Lstat(target); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := os.RemoveAll(target); err != nil {
		return false, err
	}
	return true, nil
}

func scrubUserOauthDisk(
	ctx context.Context,
	openclawDir string,
	config map[string]any,
	lookup func(string) string,
	resetAgentIDs map[string]bool,
	directRuntimeRefs map[string]bool,
) error {
	homeDir := lookup("HOME")
	if homeDir == "" {
		homeDir = "/home/node"
	}
	nativeCred := filepath.Join(homeDir, ".claude", ".credentials.json")
	nativeRemoved, err := removeFileIfPresent(nativeCred)
	if err != nil {
		return err
	}
	tmpRemoved, err := removeFileIfPresent(nativeCred + ".tmp")
	if err != nil {
		return err
	}
	if tmpRemoved {
		nativeRemoved = true
	}

	agentIDs := configuredUserAgentIDs(config)
	modelProviders := userDiskModelProviders(lookup)
	allowedRefs := userModelRefsSet()
	if nativeRemoved {
		for _, id := range agentIDs {
			resetAgentIDs[id] = true
		}
	}

	for _, agentID := range agentIDs {
		agentDir := filepath.Join(openclawDir, "agents", agentID, "agent")
		authJSON := filepath.Join(agentDir, "codex-home", "auth.json")
		authRemoved := false
		for _, candidate := range []string{authJSON, authJSON + ".tmp", authJSON + ".promote.tmp"} {
			removed, err := removeFileIfPresent(candidate)
			if err != nil {
				return err
			}
			if removed {
				authRemoved = true
			}
		}
		stagingRemoved, err := removeFileIfPresent(filepath.Join(agentDir, "codex-home.staging"))
		if err != nil {
			return err
		}

		profilesScrubbed, err := scrubAgentOauthProfiles(ctx, agentDir, agentID, lookup)
		if err != nil {
			return err
		}
		modelsScrubbed, err := projectAgentModelsJSON(agentDir, modelProviders)
		if err != nil {
			return err
		}
		sessionsPath := filepath.Join(openclawDir, "agents", agentID, "sessions", "sessions.json")
		if _, err := mutateLegacySessionStore(sessionsPath, func(entry any) bool {
			if sessionEntryUsesUnsafeRuntime(entry, directRuntimeRefs, allowedRefs) {
				return clearSessionRuntimeState(entry)
			}
			return false
		}); err != nil {
			return err
		}
		dbPath := filepath.Join(agentDir, "openclaw-agent.sqlite")
		if _, err := mutateSQLiteSessionStore(ctx, dbPath, lookup, func(entry map[string]any) bool {
			if sessionEntryUsesUnsafeRuntime(entry, directRuntimeRefs, allowedRefs) {
				return clearSessionRuntimeState(entry)
			}
			return false
		}); err != nil {
			return err
		}
		if authRemoved || stagingRemoved || profilesScrubbed || modelsScrubbed {
			resetAgentIDs[agentID] = true
		}
	}

	if err := projectUnmatchedRouteModelMetadata(openclawDir, config, modelProviders); err != nil {
		return err
	}

	for agentID := range resetAgentIDs {
		sessionsPath := filepath.Join(openclawDir, "agents", agentID, "sessions", "sessions.json")
		if _, err := mutateLegacySessionStore(sessionsPath, clearSessionRuntimeState); err != nil {
			return err
		}
		dbPath := filepath.Join(openclawDir, "agents", agentID, "agent", "openclaw-agent.sqlite")
		if _, err := mutateSQLiteSessionStore(ctx, dbPath, lookup, func(entry map[string]any) bool {
			return clearSessionRuntimeState(entry)
		}); err != nil {
			return err
		}
	}
	return nil
}

func projectUnmatchedRouteModelMetadata(openclawDir string, config map[string]any, modelProviders map[string]any) error {
	configured := false
	if agents := objectValue(config["agents"]); agents != nil {
		if entries := objectValue(agents["entries"]); entries != nil {
			if entries[unmatchedRouteID] != nil {
				configured = true
			}
		}
		if !configured {
			if list, ok := agents["list"].([]any); ok {
				for _, item := range list {
					if entry := objectValue(item); entry != nil && entry["id"] == unmatchedRouteID {
						configured = true
						break
					}
				}
			}
		}
	}
	if !configured {
		return nil
	}
	cloned := sysconfig.CloneValue(modelProviders).(map[string]any)
	for _, rawProv := range cloned {
		if prov := objectValue(rawProv); prov != nil {
			delete(prov, "apiKey")
		}
	}
	_, err := projectAgentModelsJSON(filepath.Join(openclawDir, "agents", unmatchedRouteID, "agent"), cloned)
	return err
}

func managedMattermostAccountsMap(config map[string]any) map[string]bool {
	result := map[string]bool{}
	agents := objectValue(config["agents"])
	if agents == nil {
		return result
	}
	addAgent := func(agentID string) {
		parsed := identity.ParseAgentID(agentID)
		switch parsed.Kind {
		case identity.AgentKindCoach:
			result[parsed.Username+"-coach"] = true
		case identity.AgentKindProject:
			result[parsed.Username+"-proj-"+parsed.Project] = true
		}
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			if entry := objectValue(item); entry != nil {
				if id, ok := entry["id"].(string); ok {
					addAgent(id)
				}
			}
		}
	}
	if entries := objectValue(agents["entries"]); entries != nil {
		for id := range entries {
			addAgent(id)
		}
	}
	return result
}

func singleOwnerAllowFrom(v any) (string, bool) {
	arr, ok := v.([]any)
	if !ok || len(arr) != 1 {
		return "", false
	}
	s, ok := arr[0].(string)
	if !ok || !mattermostIDRe.MatchString(s) {
		return "", false
	}
	return s, true
}

func allowFromPermitted(account map[string]any, platformOwned bool) bool {
	rawAllow, exists := account["allowFrom"]
	if !exists {
		return true
	}
	ownerID, ok := singleOwnerAllowFrom(rawAllow)
	if !ok {
		return false
	}
	if !platformOwned {
		return true
	}
	groupID, groupOK := singleOwnerAllowFrom(account["groupAllowFrom"])
	return account["dmPolicy"] == "disabled" &&
		(account["groupPolicy"] == "open" || account["groupPolicy"] == "disabled") &&
		groupOK && ownerID == groupID
}

func projectMattermostAccounts(config map[string]any, platformOwned bool) {
	channels := ensureObject(config, "channels")
	mm := ensureObject(channels, "mattermost")
	accounts := objectValue(mm["accounts"])
	if accounts == nil {
		accounts = map[string]any{}
	}
	mm["accounts"] = accounts
	managed := managedMattermostAccountsMap(config)
	for accountID, rawAcct := range accounts {
		acct := objectValue(rawAcct)
		if !platformOwned {
			if managed[accountID] && acct != nil {
				if !allowFromPermitted(acct, false) {
					delete(acct, "allowFrom")
				}
				acct["dmPolicy"] = "disabled"
			}
			continue
		}
		if !managed[accountID] || acct == nil {
			delete(accounts, accountID)
			continue
		}
		if ref, err := mmsecrets.SecretRef(accountID); err == nil {
			acct["botToken"] = ref.AsMap()
		}
		acct["baseUrl"] = mmBaseURLTemplate
		if !allowFromPermitted(acct, true) {
			delete(acct, "allowFrom")
		}
		acct["dmPolicy"] = "disabled"
		for _, k := range platformOwnedConnectionKeys {
			delete(acct, k)
		}
	}
}

func userAgentLane(agentID any) identity.AgentKind {
	s, ok := agentID.(string)
	if !ok {
		return identity.AgentKindUnknown
	}
	return identity.ParseAgentID(s).Kind
}

func projectUserAgentTools(entry map[string]any, agentID any) {
	tools := ensureObject(entry, "tools")
	delete(tools, "exec")
	fsCfg := ensureObject(tools, "fs")
	fsCfg["workspaceOnly"] = true

	lane := userAgentLane(agentID)
	switch lane {
	case identity.AgentKindCoach:
		delete(tools, "profile")
		tools["allow"] = toAnySlice(sharedCoachAllowedToolsList())
		tools["deny"] = addTools(removeTools(tools["deny"], sysconfig.UserStructuredAvailableTools()), sysconfig.UserCodeDeniedTools())
	case identity.AgentKindProject:
		delete(tools, "profile")
		tools["allow"] = toAnySlice(sysconfig.ProjectAgentAllowedTools())
		tools["deny"] = toAnySlice(sysconfig.ProjectAgentDeniedTools())
	default:
		tools["profile"] = "minimal"
		tools["allow"] = toAnySlice(sysconfig.SharedUnknownAgentAllowedTools())
		tools["deny"] = addTools(tools["deny"], sysconfig.UserCodeDeniedTools())
	}
	delete(tools, "alsoAllow")
	if lane == identity.AgentKindProject {
		tools["toolsBySender"] = map[string]any{
			"*": map[string]any{"deny": toAnySlice(sysconfig.ProductivityToolNames())},
		}
	} else {
		tools["toolsBySender"] = map[string]any{}
	}
}

func disableAgentElevatedTools(config map[string]any) {
	disableOne := func(raw any) {
		entry := objectValue(raw)
		if entry == nil {
			return
		}
		tools := objectValue(entry["tools"])
		if tools == nil {
			return
		}
		if _, exists := tools["elevated"]; exists {
			tools["elevated"] = map[string]any{"enabled": false}
		}
	}
	agents := objectValue(config["agents"])
	if agents == nil {
		return
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			disableOne(item)
		}
	}
	if entries := objectValue(agents["entries"]); entries != nil {
		for _, item := range entries {
			disableOne(item)
		}
	}
}

func applySharedPolicy(config map[string]any, lookup func(string) string) error {
	tools := ensureObject(config, "tools")
	elevated := ensureObject(tools, "elevated")
	elevated["enabled"] = false
	tools["deny"] = addTools(removeTools(tools["deny"], sysconfig.UserStructuredAvailableTools()), sysconfig.UserCodeDeniedTools())
	tools["exec"] = map[string]any{"mode": "deny"}
	subagents := ensureObject(tools, "subagents")
	subTools := ensureObject(subagents, "tools")
	subTools["deny"] = addTools(subTools["deny"], []string{"exec", "process"})

	if agents := objectValue(config["agents"]); agents != nil {
		if defaults := objectValue(agents["defaults"]); defaults != nil {
			delete(defaults, "subagents")
		}
	}

	gateway := ensureObject(config, "gateway")
	terminal := ensureObject(gateway, "terminal")
	terminal["enabled"] = false

	sessions := ensureObject(tools, "sessions")
	sessions["visibility"] = "self"

	commands := ensureObject(config, "commands")
	for _, cmd := range []string{"bash", "config", "mcp", "plugins", "debug", "restart"} {
		commands[cmd] = false
	}
	delete(commands, "ownerAllowFrom")
	if mcp := objectValue(config["mcp"]); mcp != nil {
		delete(mcp, "servers")
	}

	cron := ensureObject(config, "cron")
	triggers := ensureObject(cron, "triggers")
	triggers["enabled"] = false
	skills := ensureObject(config, "skills")
	skillsLoad := ensureObject(skills, "load")
	delete(skillsLoad, "allowSymlinkTargets")
	delete(skillsLoad, "extraDirs")
	delete(skills, "workshop")

	channels := ensureObject(config, "channels")
	mm := ensureObject(channels, "mattermost")
	delete(mm, "baseUrl")
	mm["network"] = map[string]any{"dangerouslyAllowPrivateNetwork": true}
	mm["interactions"] = map[string]any{
		"callbackBaseUrl":  "${MM_INTERACTIONS_CALLBACK_BASE_URL}",
		"allowedSourceIps": []any{"${MM_INTERACTIONS_ALLOWED_SOURCE_IPS}"},
	}
	projectMattermostAccounts(config, true)

	fsCfg := ensureObject(tools, "fs")
	fsCfg["workspaceOnly"] = true
	if agents := objectValue(config["agents"]); agents != nil {
		if list, ok := agents["list"].([]any); ok {
			for _, item := range list {
				if entry := objectValue(item); entry != nil {
					projectUserAgentTools(entry, entry["id"])
				}
			}
		}
		if entries := objectValue(agents["entries"]); entries != nil {
			for agentID, item := range entries {
				if entry := objectValue(item); entry != nil {
					projectUserAgentTools(entry, agentID)
				}
			}
		}
	}

	disableAgentElevatedTools(config)
	convergePlatformCapabilities(config, false)

	if plugins := objectValue(config["plugins"]); plugins != nil {
		if entries := objectValue(plugins["entries"]); entries != nil {
			if connEntry := objectValue(entries[connectorToolsPlugin]); connEntry != nil {
				if connCfg := objectValue(connEntry["config"]); connCfg != nil {
					delete(connCfg, "requireWriteApproval")
				}
			}
		}
	}

	if auth := objectValue(config["auth"]); auth != nil {
		if profiles := objectValue(auth["profiles"]); profiles != nil {
			if prof := objectValue(profiles[codexProfile]); prof != nil &&
				len(prof) == 2 && prof["provider"] == "openai-codex" && prof["mode"] == "oauth" {
				delete(profiles, codexProfile)
			}
		}
	}

	plugins := ensureObject(config, "plugins")
	plugins["allow"] = toAnySlice(userApprovedPlugins)
	entries := ensureObject(plugins, "entries")
	entries["codex"] = map[string]any{"enabled": false}

	return applySharedOpenShellPolicy(config, lookup)
}

func applyFullSharedPolicy(ctx context.Context, configPath string, config map[string]any, openclawDir string, lookup func(string) string) error {
	projectUserPlugins(config)
	projectUserSecretProviders(config, openclawDir)
	projectUserSpawnNamespaces(config)
	resetAgentIDs, directRuntimeRefs := scrubUserOauthConfig(config, lookup)
	_ = configPath
	if err := scrubUserOauthDisk(ctx, openclawDir, config, lookup, resetAgentIDs, directRuntimeRefs); err != nil {
		return err
	}
	return applySharedPolicy(config, lookup)
}

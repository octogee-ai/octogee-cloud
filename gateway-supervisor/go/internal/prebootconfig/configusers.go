package prebootconfig

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	SafeDefaultAgentID           = "octogee-unmatched-route"
	platformEmbeddingProvider    = "openai-compatible"
	defaultOpenAIEmbeddingsURL   = "http://llm-broker:3010/v1"
	defaultOpenAIEmbeddingsModel = "text-embedding-3-small"
	platformEmbeddingPrefix      = "agent-embedding-token-openai-"
	computerSkillsDir            = "/opt/octogee/skills/computer"
	hobbyComputerSkillsDir       = "/opt/octogee/skills/computer-x11"
	gatewayHostDesktopAuthDir    = "/run/octogee-desktop-vnc"
)

var (
	embeddingsEnabledRe = regexp.MustCompile(`^(?i)(1|true|yes|on)$`)
	desktopTools        = []string{"browser", "computer", "nodes", "file-transfer", "ollama"}
	fileTransferCmds    = []string{
		"file.stat",
		"file.fetch",
		"dir.list",
		"dir.fetch",
		"file.create",
		"file.write",
		"workspace.memory",
		"workspace.skills",
	}
)

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func PlatformOpenAIEmbeddingsEnabled(lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	return embeddingsEnabledRe.MatchString(lookup("OPENAI_EMBEDDINGS_ENABLED"))
}

func PlatformOpenAIEmbeddingSecretID(agentID string) string {
	return platformEmbeddingPrefix + agentID
}

func normalizedNonEmpty(val, fallback string) string {
	trimmed := strings.TrimSpace(val)
	if trimmed != "" {
		return trimmed
	}
	return fallback
}

func normalizedBaseURL(val string) string {
	return strings.TrimRight(normalizedNonEmpty(val, defaultOpenAIEmbeddingsURL), "/")
}

func PlatformOpenAIEmbeddingMemorySearch(agentID string, lookup func(string) string) map[string]any {
	if lookup == nil {
		lookup = os.Getenv
	}
	return map[string]any{
		"provider": platformEmbeddingProvider,
		"remote": map[string]any{
			"baseUrl": normalizedBaseURL(lookup("PLATFORM_OPENAI_BASE_URL")),
			"apiKey": map[string]any{
				"source":   "exec",
				"provider": "gcp-secret-manager",
				"id":       PlatformOpenAIEmbeddingSecretID(agentID),
			},
		},
		"model": normalizedNonEmpty(lookup("OPENAI_EMBEDDINGS_MODEL"), defaultOpenAIEmbeddingsModel),
	}
}

func gatewayVM(lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		return false
	}
	kind := lookup("GATEWAY_RUNTIME_KIND")
	return kind == "gce-vm" || (kind == "cluster" && lookup("GATEWAY_COMPUTER_DESKTOP") == "x11")
}

func objectAt(parent map[string]any, key string) (map[string]any, error) {
	val, exists := parent[key]
	if !exists {
		created := map[string]any{}
		parent[key] = created
		return created, nil
	}
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("OpenClaw computer browser requires object %s", key)
	}
	return m, nil
}

func stringListAt(parent map[string]any, key string) ([]string, error) {
	val, exists := parent[key]
	if !exists {
		return nil, nil
	}
	arr, ok := val.([]any)
	if !ok {
		return nil, fmt.Errorf("OpenClaw computer browser requires string array %s", key)
	}
	out := make([]string, len(arr))
	for i, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("OpenClaw computer browser requires string array %s", key)
		}
		out[i] = s
	}
	return out, nil
}

func unionStrings(base, extra []string) []any {
	seen := make(map[string]bool, len(base))
	out := make([]any, 0, len(base))
	for _, s := range base {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range extra {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func ApplyComputerBrowserAgentPolicy(agent map[string]any, lookup func(string) string) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !gatewayVM(lookup) {
		return nil
	}
	ownerSlug, _ := identity.UserClaimSlug(lookup)
	idStr, _ := agent["id"].(string)
	if ownerSlug != "" && idStr == "octogee-"+ownerSlug+"-coach" {
		tools, ok := agent["tools"].(map[string]any)
		if !ok || tools == nil {
			return nil
		}
		tools["profile"] = "full"
		delete(tools, "allow")
		existingDeny, err := stringListAt(tools, "deny")
		if err != nil {
			return err
		}
		desktopSet := make(map[string]bool, len(desktopTools))
		for _, dt := range desktopTools {
			desktopSet[dt] = true
		}
		var filtered []any
		for _, tool := range existingDeny {
			if !desktopSet[tool] {
				filtered = append(filtered, tool)
			}
		}
		if len(filtered) > 0 {
			tools["deny"] = filtered
		} else {
			delete(tools, "deny")
		}
		return nil
	}
	tools, err := objectAt(agent, "tools")
	if err != nil {
		return err
	}
	existingDeny, err := stringListAt(tools, "deny")
	if err != nil {
		return err
	}
	tools["deny"] = unionStrings(existingDeny, desktopTools)
	return nil
}

func ApplyOpenClawComputerBrowserConfig(config map[string]any, lookup func(string) string) (bool, error) {
	if !gatewayVM(lookup) {
		return false, nil
	}
	before := sysconfig.CloneValue(config)
	desktop, err := objectAt(config, "desktop")
	if err != nil {
		return false, err
	}
	host, err := objectAt(desktop, "host")
	if err != nil {
		return false, err
	}
	passwordFile := gatewayHostDesktopAuthDir + "/password"
	if lookup("GATEWAY_COMPUTER_DESKTOP") == "x11" {
		passwordFile = "/run/user/1000/octogee-openclaw-vnc/password"
	}
	host["enabled"] = true
	host["managed"] = false
	host["port"] = float64(5901)
	host["passwordFile"] = passwordFile

	browser, err := objectAt(config, "browser")
	if err != nil {
		return false, err
	}
	browser["enabled"] = true
	browser["defaultProfile"] = "computer"
	browser["headless"] = false
	browser["attachOnly"] = true
	browser["cdpUrl"] = "http://127.0.0.1:9222"
	profiles, err := objectAt(browser, "profiles")
	if err != nil {
		return false, err
	}
	profiles["computer"] = map[string]any{
		"driver":     "openclaw",
		"cdpUrl":     "http://127.0.0.1:9222",
		"attachOnly": true,
	}

	plugins, err := objectAt(config, "plugins")
	if err != nil {
		return false, err
	}
	existingAllow, err := stringListAt(plugins, "allow")
	if err != nil {
		return false, err
	}
	plugins["allow"] = unionStrings(existingAllow, []string{"browser", "cua-computer", "file-transfer", "ollama"})
	entries, err := objectAt(plugins, "entries")
	if err != nil {
		return false, err
	}
	for _, id := range []string{"browser", "file-transfer", "ollama"} {
		entry, err := objectAt(entries, id)
		if err != nil {
			return false, err
		}
		entry["enabled"] = true
	}
	ftEntry, err := objectAt(entries, "file-transfer")
	if err != nil {
		return false, err
	}
	ftConfig, err := objectAt(ftEntry, "config")
	if err != nil {
		return false, err
	}
	ftNodes, err := objectAt(ftConfig, "nodes")
	if err != nil {
		return false, err
	}
	filePolicy, err := objectAt(ftNodes, "octogee-desktop")
	if err != nil {
		return false, err
	}
	if _, exists := filePolicy["ask"]; !exists {
		filePolicy["ask"] = "on-miss"
	}
	olEntry, err := objectAt(entries, "ollama")
	if err != nil {
		return false, err
	}
	olConfig, err := objectAt(olEntry, "config")
	if err != nil {
		return false, err
	}
	discovery, err := objectAt(olConfig, "discovery")
	if err != nil {
		return false, err
	}
	if _, exists := discovery["enabled"]; !exists {
		discovery["enabled"] = false
	}

	tools, err := objectAt(config, "tools")
	if err != nil {
		return false, err
	}
	tools["profile"] = "full"
	delete(tools, "allow")

	skills, err := objectAt(config, "skills")
	if err != nil {
		return false, err
	}
	skillLoad, err := objectAt(skills, "load")
	if err != nil {
		return false, err
	}
	computerSkills := computerSkillsDir
	if lookup("GATEWAY_COMPUTER_DESKTOP") == "x11" {
		computerSkills = hobbyComputerSkillsDir
	}
	extraDirs, err := stringListAt(skillLoad, "extraDirs")
	if err != nil {
		return false, err
	}
	var retainedDirs []string
	for _, d := range extraDirs {
		if d != computerSkillsDir && d != hobbyComputerSkillsDir {
			retainedDirs = append(retainedDirs, d)
		}
	}
	skillLoad["extraDirs"] = unionStrings(retainedDirs, []string{computerSkills})

	gw, err := objectAt(config, "gateway")
	if err != nil {
		return false, err
	}
	nodes, err := objectAt(gw, "nodes")
	if err != nil {
		return false, err
	}
	nodes["browser"] = map[string]any{"mode": "off"}
	commands, err := objectAt(nodes, "commands")
	if err != nil {
		return false, err
	}
	existingCmdAllow, err := stringListAt(commands, "allow")
	if err != nil {
		return false, err
	}
	commands["allow"] = unionStrings(existingCmdAllow, fileTransferCmds)
	delete(commands, "deny")

	agents, err := objectAt(config, "agents")
	if err != nil {
		return false, err
	}
	if rawList, exists := agents["list"]; exists {
		list, ok := rawList.([]any)
		if !ok {
			return false, errors.New("OpenClaw computer browser requires agents.list array")
		}
		for _, item := range list {
			agentMap, ok := item.(map[string]any)
			if !ok || agentMap == nil {
				return false, errors.New("OpenClaw computer browser requires object agent")
			}
			if err := ApplyComputerBrowserAgentPolicy(agentMap, lookup); err != nil {
				return false, err
			}
		}
	}
	if _, exists := agents["entries"]; exists {
		entriesMap, err := objectAt(agents, "entries")
		if err != nil {
			return false, err
		}
		for id, rawAgent := range entriesMap {
			agentMap, ok := rawAgent.(map[string]any)
			if !ok || agentMap == nil {
				return false, fmt.Errorf("OpenClaw computer browser requires object agent %s", id)
			}
			policy := sysconfig.CloneValue(agentMap).(map[string]any)
			policy["id"] = id
			if err := ApplyComputerBrowserAgentPolicy(policy, lookup); err != nil {
				return false, err
			}
			if t, hasTools := policy["tools"]; hasTools {
				agentMap["tools"] = t
			}
		}
	}
	return !sysconfig.JSONEqual(before, config), nil
}

func ApplyConnectorApprovalDelivery(config map[string]any) (bool, error) {
	prev, hasPrev := config["approvals"]
	var approvals map[string]any
	if !hasPrev || prev == nil {
		approvals = map[string]any{}
	} else {
		m, ok := prev.(map[string]any)
		if !ok {
			return false, errors.New("OpenClaw approvals must be an object")
		}
		approvals = m
	}
	var plugin map[string]any
	rawPlugin, hasPlugin := approvals["plugin"]
	if !hasPlugin || rawPlugin == nil {
		plugin = map[string]any{}
	} else {
		m, ok := rawPlugin.(map[string]any)
		if !ok {
			return false, errors.New("OpenClaw plugin approvals must be an object")
		}
		plugin = m
	}
	before := sysconfig.CloneValue(approvals)
	nextPlugin := map[string]any{
		"enabled": true,
		"mode":    "session",
	}
	for k, v := range plugin {
		nextPlugin[k] = v
	}
	approvals["plugin"] = nextPlugin
	config["approvals"] = approvals
	if !hasPrev {
		return true, nil
	}
	return !sysconfig.JSONEqual(before, approvals), nil
}

func BuildSafeDefaultAgent(lookup func(string) string) map[string]any {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	openclawDir := lookup("OPENCLAW_DIR")
	if openclawDir == "" {
		openclawDir = "/home/node/.openclaw"
	}
	agent := map[string]any{
		"id":        SafeDefaultAgentID,
		"name":      "Unmatched Mattermost route",
		"workspace": openclawDir + "/workspace-" + SafeDefaultAgentID,
		"tools": map[string]any{
			"profile":       "minimal",
			"allow":         toAnySlice(sysconfig.SharedUnknownAgentAllowedTools()),
			"deny":          toAnySlice(sysconfig.UserCodeDeniedTools()),
			"fs":            map[string]any{"workspaceOnly": true},
			"toolsBySender": map[string]any{},
		},
	}
	_ = ApplyComputerBrowserAgentPolicy(agent, lookup)
	return agent
}

func prepareGatewayAgentEntry(agent any, lookup func(string) string) any {
	rec, ok := agent.(map[string]any)
	if !ok || rec == nil {
		return agent
	}
	entry := sysconfig.CloneValue(rec).(map[string]any)
	delete(entry, "default")
	_ = ApplyComputerBrowserAgentPolicy(entry, lookup)
	return entry
}

func GatewayAgentRoster(agents []any, builderSlug string, lookup func(string) string) []any {
	withoutDefault := make([]any, 0, len(agents))
	for _, agent := range agents {
		if rec, ok := agent.(map[string]any); ok && rec != nil {
			if rec["id"] == SafeDefaultAgentID {
				continue
			}
		}
		withoutDefault = append(withoutDefault, prepareGatewayAgentEntry(agent, lookup))
	}
	if builderSlug == "" {
		out := []any{BuildSafeDefaultAgent(lookup)}
		out = append(out, withoutDefault...)
		return out
	}
	return withoutDefault
}

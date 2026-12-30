package prebootconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	fallbackGitName        = "Octogee Builder"
	fallbackGitEmailDomain = "users.noreply.octogee.com"
	fallbackGitLocal       = "builder"
)

var (
	managedAgentIDRe   = regexp.MustCompile(`^octogee-[a-z0-9][a-z0-9-]{0,62}-coach$`)
	slugFromCoachIDRe  = regexp.MustCompile(`^octogee-(.+)-coach$`)
	mattermostReplyTo  = map[string]bool{"off": true, "first": true, "all": true, "batched": true}
	mattermostStream   = map[string]bool{"off": true, "partial": true, "block": true, "progress": true}
	protoPollutionKeys = map[string]bool{"__proto__": true, "constructor": true, "prototype": true}
	storeFamilies      = []string{"state", "agent", "workboard", "logbook", "team-reports"}
)

type GatewayStoreMigrationRequiredError struct {
	Family string
}

func (e *GatewayStoreMigrationRequiredError) Error() string {
	return fmt.Sprintf(
		"Retained SQLite-configured Gateway stores cannot start under the PostgreSQL-only policy. Keep the Gateway stopped, preserve its current config and stores, run native openclaw doctor --fix --non-interactive, then openclaw database port --family %s --to postgres. Port every other SQLite-configured family individually before restarting; do not change engine selectors by hand.",
		e.Family,
	)
}

func ShouldMaterializeAnthropicBrokerProfiles(lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	gwClass := lookup("GATEWAY_CLASS")
	return gwClass == "shared" || identity.IsIsolatedGatewayClassValue(gwClass)
}

func OpenClawDir(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if configured := strings.TrimSpace(lookup("OPENCLAW_DIR")); configured != "" {
		return configured
	}
	if home := strings.TrimSpace(lookup("HOME")); home != "" {
		return filepath.Join(home, ".openclaw")
	}
	return "/home/node/.openclaw"
}

func OpenClawConfigPath(lookup func(string) string) string {
	if lookup == nil {
		lookup = os.Getenv
	}
	if configured := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH")); configured != "" {
		return configured
	}
	return filepath.Join(OpenClawDir(lookup), "openclaw.json")
}

func objectProperty(parent map[string]any, key string) map[string]any {
	if parent == nil {
		return nil
	}
	m, ok := parent[key].(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func ensureNullishObjectProperty(parent map[string]any, key string) map[string]any {
	if parent == nil {
		return nil
	}
	val, exists := parent[key]
	if !exists || val == nil {
		created := map[string]any{}
		parent[key] = created
		return created
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

func removeSharedToolProfile(config map[string]any) bool {
	tools := objectProperty(config, "tools")
	if tools == nil {
		return false
	}
	allow, ok := tools["allow"].([]any)
	if !ok || len(allow) == 0 {
		return false
	}
	if _, hasProfile := tools["profile"]; hasProfile {
		delete(tools, "profile")
		return true
	}
	return false
}

func RemoveRetiredCompactionMode(config map[string]any) bool {
	agents := objectProperty(config, "agents")
	compaction := objectProperty(objectProperty(agents, "defaults"), "compaction")
	if compaction == nil {
		return false
	}
	if _, hasMode := compaction["mode"]; hasMode {
		delete(compaction, "mode")
		return true
	}
	return false
}

func applyMattermostAccountSessionPolicy(account map[string]any, configPath string, logFn func(string)) bool {
	changed := false
	for _, key := range []string{"agentActivity", "threadDirectMessages"} {
		if _, exists := account[key]; exists {
			delete(account, key)
			changed = true
			logFn(fmt.Sprintf("removed unsupported %s.%s", configPath, key))
		}
	}
	if account["threadSessionScope"] != "channel" {
		account["threadSessionScope"] = "channel"
		changed = true
		logFn(fmt.Sprintf("set %s.threadSessionScope=channel", configPath))
	}
	return changed
}

func applyMattermostQueuePolicy(config map[string]any, logFn func(string)) bool {
	messages := ensureNullishObjectProperty(config, "messages")
	queue := ensureNullishObjectProperty(messages, "queue")
	byChannel := ensureNullishObjectProperty(queue, "byChannel")
	if byChannel == nil || byChannel["mattermost"] == "steer" {
		return false
	}
	byChannel["mattermost"] = "steer"
	logFn("set messages.queue.byChannel.mattermost=steer")
	return true
}

func configuredMattermostMode(lookup func(string) string, name string, allowed map[string]bool, order []string) (string, error) {
	val := strings.TrimSpace(lookup(name))
	if val == "" {
		return "", nil
	}
	if !allowed[val] {
		return "", fmt.Errorf("%s=%s is not one of %s", name, val, strings.Join(order, ", "))
	}
	return val, nil
}

func applyMattermostStreamingDefaults(mattermost map[string]any, streamingMode string, logFn func(string)) bool {
	changed := false
	streaming := ensureNullishObjectProperty(mattermost, "streaming")
	if streaming != nil && streamingMode != "" {
		if v, exists := streaming["mode"]; !exists || v == nil {
			streaming["mode"] = streamingMode
			changed = true
			logFn(fmt.Sprintf("set channels.mattermost.streaming.mode=%s", streamingMode))
		}
	}
	preview := ensureNullishObjectProperty(streaming, "preview")
	if preview != nil {
		if v, exists := preview["toolProgress"]; !exists || v == nil {
			preview["toolProgress"] = true
			changed = true
			logFn("set channels.mattermost.streaming.preview.toolProgress=true")
		}
	}
	var progress map[string]any
	if streaming != nil && (preview == nil || preview["toolProgress"] != false) {
		progress = ensureNullishObjectProperty(streaming, "progress")
	}
	if progress != nil {
		if v, exists := progress["toolProgress"]; !exists || v == nil {
			progress["toolProgress"] = true
			changed = true
			logFn("set channels.mattermost.streaming.progress.toolProgress=true")
		}
	}
	return changed
}

func migrateMattermostAccountMessageActions(mattermost, actions map[string]any, logFn func(string)) bool {
	changed := false
	accounts := objectProperty(mattermost, "accounts")
	if accounts == nil {
		return false
	}
	for accountID, rawAcct := range accounts {
		acct, ok := rawAcct.(map[string]any)
		if !ok || acct == nil {
			continue
		}
		acctActions := objectProperty(acct, "actions")
		if acctActions == nil {
			continue
		}
		acctMsgs, hasMsgs := acctActions["messages"]
		if !hasMsgs || acctMsgs == nil {
			continue
		}
		for _, gate := range []string{"messageWrites", "fileDownloads"} {
			if v, exists := acctActions[gate]; exists && v != nil {
				continue
			}
			if actions != nil {
				if v, exists := actions[gate]; exists && v != nil {
					continue
				}
			}
			effective := acctMsgs
			if effective == nil && actions != nil {
				effective = actions["messages"]
			}
			acctActions[gate] = effective != false
			changed = true
			logFn(fmt.Sprintf("set channels.mattermost.accounts.%s.actions.%s=%v", accountID, gate, acctActions[gate]))
		}
	}
	return changed
}

func applyMattermostActionDefaults(mattermost map[string]any, logFn func(string)) bool {
	actions := ensureNullishObjectProperty(mattermost, "actions")
	changed := migrateMattermostAccountMessageActions(mattermost, actions, logFn)
	for _, gate := range []string{"messages", "pins", "search", "memberInfo"} {
		if actions == nil {
			continue
		}
		if v, exists := actions[gate]; exists && v != nil {
			continue
		}
		actions[gate] = true
		changed = true
		logFn(fmt.Sprintf("set channels.mattermost.actions.%s=true", gate))
	}
	for _, gate := range []string{"messageWrites", "fileDownloads"} {
		if actions == nil {
			continue
		}
		if v, exists := actions[gate]; exists && v != nil {
			continue
		}
		actions[gate] = actions["messages"] != false
		changed = true
		logFn(fmt.Sprintf("set channels.mattermost.actions.%s=%v", gate, actions[gate]))
	}
	if v, exists := mattermost["reactionNotifications"]; !exists || v == nil {
		mattermost["reactionNotifications"] = "own"
		changed = true
		logFn("set channels.mattermost.reactionNotifications=own")
	}
	if v, exists := mattermost["joinIntro"]; !exists || v == nil {
		mattermost["joinIntro"] = true
		changed = true
		logFn("set channels.mattermost.joinIntro=true")
	}
	return changed
}

func applyMattermostAckReactionDefaults(config map[string]any, logFn func(string)) bool {
	messages := ensureNullishObjectProperty(config, "messages")
	if messages == nil {
		return false
	}
	if v, exists := messages["ackReactionScope"]; exists && v != nil {
		return false
	}
	messages["ackReactionScope"] = "all"
	logFn("set messages.ackReactionScope=all")
	return true
}

func disableMattermostNativeCommands(container map[string]any, configPath string, logFn func(string)) bool {
	commands := ensureNullishObjectProperty(container, "commands")
	if commands == nil || commands["native"] == false {
		return false
	}
	commands["native"] = false
	logFn(fmt.Sprintf("forced %s.commands.native=false", configPath))
	return true
}

func applyMattermostAccountPatches(mattermost map[string]any, logFn func(string)) bool {
	accounts := objectProperty(mattermost, "accounts")
	if accounts == nil {
		return false
	}
	changed := false
	for accountID, rawAcct := range accounts {
		acct, ok := rawAcct.(map[string]any)
		if !ok || acct == nil {
			continue
		}
		cfgPath := "channels.mattermost.accounts." + accountID
		if applyMattermostAccountSessionPolicy(acct, cfgPath, logFn) {
			changed = true
		}
		if disableMattermostNativeCommands(acct, cfgPath, logFn) {
			changed = true
		}
	}
	return changed
}

func ApplyMattermostPreBootPatches(config map[string]any, lookup func(string) string, logFn func(string)) (bool, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	replyToMode, err := configuredMattermostMode(lookup, "MM_REPLY_TO_MODE", mattermostReplyTo, []string{"off", "first", "all", "batched"})
	if err != nil {
		return false, err
	}
	streamingMode, err := configuredMattermostMode(lookup, "MM_STREAMING_MODE", mattermostStream, []string{"off", "partial", "block", "progress"})
	if err != nil {
		return false, err
	}
	mattermost := objectProperty(objectProperty(config, "channels"), "mattermost")
	if mattermost == nil {
		return false, nil
	}
	changed := applyMattermostAccountSessionPolicy(mattermost, "channels.mattermost", logFn)
	if applyMattermostQueuePolicy(config, logFn) {
		changed = true
	}
	if replyToMode != "" {
		if v, exists := mattermost["replyToMode"]; !exists || v == nil {
			mattermost["replyToMode"] = replyToMode
			changed = true
			logFn(fmt.Sprintf("set channels.mattermost.replyToMode=%s", replyToMode))
		}
	}
	if applyMattermostStreamingDefaults(mattermost, streamingMode, logFn) {
		changed = true
	}
	if applyMattermostActionDefaults(mattermost, logFn) {
		changed = true
	}
	if applyMattermostAckReactionDefaults(config, logFn) {
		changed = true
	}
	if identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) && sysconfig.ProjectIsolatedMattermostRootEndpoint(mattermost) {
		changed = true
		logFn("reconciled platform ownership of the root Mattermost endpoint")
	}
	if disableMattermostNativeCommands(mattermost, "channels.mattermost", logFn) {
		changed = true
	}
	if applyMattermostAccountPatches(mattermost, logFn) {
		changed = true
	}
	return changed, nil
}

type mattermostBindingInfo struct {
	agentID   string
	accountID string
	hasPeer   bool
}

func parseMattermostBindingFacts(val any) (mattermostBindingInfo, bool) {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return mattermostBindingInfo{}, false
	}
	agentID, ok := m["agentId"].(string)
	if !ok {
		return mattermostBindingInfo{}, false
	}
	match, ok := m["match"].(map[string]any)
	if !ok || match == nil || match["channel"] != "mattermost" {
		return mattermostBindingInfo{}, false
	}
	accountID, ok := match["accountId"].(string)
	if !ok {
		return mattermostBindingInfo{}, false
	}
	_, hasPeer := match["peer"]
	return mattermostBindingInfo{
		agentID:   agentID,
		accountID: accountID,
		hasPeer:   hasPeer,
	}, true
}

func managedAgentIDForMattermostAccount(accountID string) string {
	if strings.Contains(accountID, "-proj-") {
		agentID := "octogee-" + accountID + "-coach"
		parsed := identity.ParseAgentID(agentID)
		if parsed.Kind == identity.AgentKindProject && parsed.Username+"-proj-"+parsed.Project == accountID {
			return agentID
		}
		return ""
	}
	if strings.HasSuffix(accountID, "-coach") {
		agentID := "octogee-" + accountID
		parsed := identity.ParseAgentID(agentID)
		if parsed.Kind == identity.AgentKindCoach && parsed.Username+"-coach" == accountID {
			return agentID
		}
		return ""
	}
	return ""
}

func applySharedDefaultAgent(config map[string]any, lookup func(string) string) (bool, error) {
	agents := ensureNullishObjectProperty(config, "agents")
	if agents == nil {
		return false, errors.New("shared routing safety requires an agents object")
	}
	changed := false
	if rawList, exists := agents["list"]; exists && rawList != nil {
		list, ok := rawList.([]any)
		if !ok {
			return false, errors.New("shared routing safety requires agents.list to be an array")
		}
		next := GatewayAgentRoster(list, "", lookup)
		if !sysconfig.JSONEqual(list, next) {
			agents["list"] = next
			changed = true
		}
	} else {
		rawEntries, hasEntries := agents["entries"]
		if !hasEntries || rawEntries == nil {
			agents["list"] = GatewayAgentRoster(nil, "", lookup)
			changed = true
		} else {
			entries, ok := rawEntries.(map[string]any)
			if !ok {
				return false, errors.New("shared routing safety requires agents.entries to be an object")
			}
			keys := make([]string, 0, len(entries))
			for id := range entries {
				keys = append(keys, id)
			}
			sort.Strings(keys)
			list := make([]any, 0, len(keys))
			for _, id := range keys {
				entryMap, ok := entries[id].(map[string]any)
				if !ok || entryMap == nil {
					return false, errors.New("shared routing safety requires every agent entry to be an object")
				}
				cloned := sysconfig.CloneValue(entryMap).(map[string]any)
				cloned["id"] = id
				list = append(list, cloned)
			}
			rostered := GatewayAgentRoster(list, "", lookup)
			nextEntries := make(map[string]any, len(rostered))
			for _, item := range rostered {
				rec, ok := item.(map[string]any)
				if !ok || rec == nil {
					continue
				}
				id, _ := rec["id"].(string)
				rest := make(map[string]any, len(rec))
				for k, v := range rec {
					if k != "id" {
						rest[k] = v
					}
				}
				nextEntries[id] = rest
			}
			if !sysconfig.JSONEqual(entries, nextEntries) {
				agents["entries"] = nextEntries
				changed = true
			}
		}
	}
	if agents["ownership"] != "explicit" {
		agents["ownership"] = "explicit"
		changed = true
	}
	return changed, nil
}

func ApplySharedGatewayAllowlistPatch(config map[string]any, lookup func(string) string, logFn func(string)) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	if identity.IsIsolatedGatewayClassValue(strings.TrimSpace(lookup("GATEWAY_CLASS"))) {
		return false
	}
	changed := false
	strip := func(id string, entry map[string]any) map[string]any {
		var memorySearch map[string]any
		if PlatformOpenAIEmbeddingsEnabled(lookup) {
			memorySearch = PlatformOpenAIEmbeddingMemorySearch(id, lookup)
		}
		kept, dropped := sysconfig.StripSharedGatewayAgentEntry(entry, memorySearch)
		if len(dropped) == 0 {
			return nil
		}
		logFn(fmt.Sprintf("removed fields outside the shared agent entry allowlist from %s: %s", id, strings.Join(dropped, ", ")))
		changed = true
		return kept
	}
	agents := objectProperty(config, "agents")
	if list, ok := agents["list"].([]any); ok {
		for i, item := range list {
			rec, ok := item.(map[string]any)
			id, _ := rec["id"].(string)
			if !ok || !managedAgentIDRe.MatchString(id) {
				continue
			}
			if kept := strip(id, rec); kept != nil {
				list[i] = kept
			}
		}
	}
	entries := objectProperty(agents, "entries")
	for id, item := range entries {
		rec, ok := item.(map[string]any)
		if !ok || !managedAgentIDRe.MatchString(id) {
			continue
		}
		if kept := strip(id, rec); kept != nil {
			entries[id] = kept
		}
	}
	accounts := objectProperty(objectProperty(objectProperty(config, "channels"), "mattermost"), "accounts")
	for id, item := range accounts {
		rec, ok := item.(map[string]any)
		if !ok || managedAgentIDForMattermostAccount(id) == "" {
			continue
		}
		reconciled, repairable := sysconfig.ReconcileSharedGatewayMattermostAccount(rec)
		if sysconfig.JSONEqual(rec, reconciled) {
			continue
		}
		var dropped []string
		for key := range rec {
			if _, kept := reconciled[key]; !kept {
				dropped = append(dropped, key)
			}
		}
		sort.Strings(dropped)
		if len(dropped) > 0 {
			logFn(fmt.Sprintf("removed fields outside the shared Mattermost account allowlist from %s: %s", id, strings.Join(dropped, ", ")))
		}
		if !repairable {
			logFn(fmt.Sprintf("disabled Mattermost account %s: no valid Mattermost user allowlist", id))
		}
		accounts[id] = reconciled
		changed = true
	}
	return changed
}

func ApplySharedMattermostRoutingSafetyPatch(config map[string]any, lookup func(string) string, logFn func(string)) (bool, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	if identity.IsIsolatedGatewayClassValue(strings.TrimSpace(lookup("GATEWAY_CLASS"))) {
		return false, nil
	}
	changed, err := applySharedDefaultAgent(config, lookup)
	if err != nil {
		return false, err
	}
	if changed {
		logFn("converged the non-tenant agent roster for unmatched routes")
	}
	mattermost := objectProperty(objectProperty(config, "channels"), "mattermost")
	accounts := objectProperty(mattermost, "accounts")
	if accounts == nil {
		return changed, nil
	}
	var bindings []any
	if rawBindings, exists := config["bindings"]; exists && rawBindings != nil {
		arr, ok := rawBindings.([]any)
		if !ok {
			return false, errors.New("shared routing safety requires bindings to be an array")
		}
		bindings = arr
	}
	configuredIDs := make(map[string]bool)
	for _, id := range sysconfig.AgentIDsFromConfigMap(config) {
		configuredIDs[id] = true
	}
	routes := make(map[string]string)
	quarantined := make(map[string]bool)
	accountKeys := make([]string, 0, len(accounts))
	for k := range accounts {
		accountKeys = append(accountKeys, k)
	}
	sort.Strings(accountKeys)
	for _, accountID := range accountKeys {
		agentID := managedAgentIDForMattermostAccount(accountID)
		if agentID != "" && configuredIDs[agentID] {
			routes[accountID] = agentID
			continue
		}
		quarantined[accountID] = true
		if agentID != "" {
			logFn("refused account route without managed agent for " + accountID)
		} else {
			logFn("refused unmanaged account route for " + accountID)
		}
	}
	if len(routes) == 0 && len(quarantined) == 0 {
		return changed, nil
	}
	retained := make([]any, 0, len(bindings))
	present := make(map[string]bool)
	for _, b := range bindings {
		facts, ok := parseMattermostBindingFacts(b)
		if !ok {
			retained = append(retained, b)
			continue
		}
		if quarantined[facts.accountID] {
			continue
		}
		if inferred, has := routes[facts.accountID]; has && inferred != facts.agentID {
			continue
		}
		retained = append(retained, b)
		if !facts.hasPeer {
			present[facts.accountID+"\x00"+facts.agentID] = true
		}
	}
	for _, accountID := range accountKeys {
		agentID, ok := routes[accountID]
		if !ok {
			continue
		}
		key := accountID + "\x00" + agentID
		if present[key] {
			continue
		}
		retained = append(retained, map[string]any{
			"agentId": agentID,
			"match": map[string]any{
				"channel":   "mattermost",
				"accountId": accountID,
			},
		})
	}
	if !sysconfig.JSONEqual(bindings, retained) {
		config["bindings"] = retained
		changed = true
		logFn(fmt.Sprintf("converged Mattermost account routes (stable=%d, quarantined=%d)", len(routes), len(quarantined)))
	}
	return changed, nil
}

func ApplyAnthropicBaseUrlPatch(config map[string]any, lookup func(string) string, logFn func(string)) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	baseURL := lookup("ANTHROPIC_BASE_URL")
	if baseURL == "" {
		return false
	}
	changed := false
	auth := ensureNullishObjectProperty(config, "auth")
	profiles := ensureNullishObjectProperty(auth, "profiles")
	if profiles != nil {
		if v, exists := profiles["anthropic:default"]; !exists || v == nil {
			profiles["anthropic:default"] = map[string]any{
				"provider": "anthropic",
				"mode":     "api_key",
			}
		}
		if ap := objectProperty(profiles, "anthropic:default"); ap != nil {
			if _, hasBase := ap["baseUrl"]; hasBase {
				delete(ap, "baseUrl")
				changed = true
				logFn("removed stale auth.profiles.anthropic:default.baseUrl (OpenClaw expects provider baseUrl)")
			}
		}
	}
	models := ensureNullishObjectProperty(config, "models")
	providers := ensureNullishObjectProperty(models, "providers")
	if providers == nil {
		return changed
	}
	if v, exists := providers["anthropic"]; !exists || v == nil {
		providers["anthropic"] = map[string]any{}
	}
	ap := objectProperty(providers, "anthropic")
	if ap == nil {
		return changed
	}
	if ap["baseUrl"] != baseURL {
		ap["baseUrl"] = baseURL
		changed = true
		logFn("Anthropic provider baseUrl synced from ANTHROPIC_BASE_URL env var")
	}
	return changed
}

func applyPlatformBrokerProviderPatch(config map[string]any, lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !ShouldMaterializeAnthropicBrokerProfiles(lookup) {
		return false
	}
	envMap := map[string]string{
		"OPENROUTER_BASE_URL":      lookup("OPENROUTER_BASE_URL"),
		"PLATFORM_OPENAI_BASE_URL": lookup("PLATFORM_OPENAI_BASE_URL"),
		"PLATFORM_VERTEX_BASE_URL": lookup("PLATFORM_VERTEX_BASE_URL"),
		"PLATFORM_META_BASE_URL":   lookup("PLATFORM_META_BASE_URL"),
	}
	expected := sysconfig.PlatformBrokerProviderDeclarations(envMap)
	models := ensureNullishObjectProperty(config, "models")
	providers := ensureNullishObjectProperty(models, "providers")
	if providers == nil {
		return false
	}
	changed := false
	for _, id := range []string{OpenRouterPlatformProviderID, OpenAIPlatformProviderID, VertexPlatformProviderID, MetaPlatformProviderID} {
		if decl, ok := expected[id]; ok {
			if sysconfig.JSONEqual(providers[id], decl) {
				continue
			}
			providers[id] = decl
			changed = true
		} else {
			if _, exists := providers[id]; !exists {
				continue
			}
			delete(providers, id)
			changed = true
		}
	}
	return changed
}

func applyBuilderMemoryDefaults(config map[string]any) (bool, error) {
	tools := ensureNullishObjectProperty(config, "tools")
	memory := ensureNullishObjectProperty(config, "memory")
	sessions := ensureNullishObjectProperty(tools, "sessions")
	search := ensureNullishObjectProperty(memory, "search")
	experimental := ensureNullishObjectProperty(search, "experimental")
	if sessions == nil || search == nil || experimental == nil {
		return false, errors.New("Invalid Builder session or memory search configuration")
	}
	changed := false
	if sessions["visibility"] != "self" && sessions["visibility"] != "agent" {
		sessions["visibility"] = "agent"
		changed = true
	}
	if _, exists := experimental["sessionMemory"]; !exists {
		experimental["sessionMemory"] = true
		changed = true
	}
	if _, exists := search["sources"]; !exists && experimental["sessionMemory"] == true {
		search["sources"] = []any{"memory", "sessions"}
		changed = true
	}
	return changed, nil
}

func ApplyMemorySearchPlatformEmbeddingsPatch(config map[string]any, lookup func(string) string, logFn func(string)) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	if !PlatformOpenAIEmbeddingsEnabled(lookup) {
		return false
	}
	agents := objectProperty(config, "agents")
	if agents == nil {
		return false
	}
	type candidate struct {
		id    string
		entry map[string]any
	}
	var candidates []candidate
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			rec, ok := item.(map[string]any)
			if !ok || rec == nil {
				continue
			}
			if id, ok := rec["id"].(string); ok && managedAgentIDRe.MatchString(id) {
				candidates = append(candidates, candidate{id: id, entry: rec})
			}
		}
	}
	if entries := objectProperty(agents, "entries"); entries != nil {
		for id, item := range entries {
			if !managedAgentIDRe.MatchString(id) {
				continue
			}
			if rec, ok := item.(map[string]any); ok && rec != nil {
				candidates = append(candidates, candidate{id: id, entry: rec})
			}
		}
	}
	patched := 0
	for _, c := range candidates {
		if _, hasLegacy := c.entry["memorySearch"]; hasLegacy {
			continue
		}
		memory := ensureNullishObjectProperty(c.entry, "memory")
		if memory == nil {
			continue
		}
		if _, hasSearch := memory["search"]; hasSearch {
			continue
		}
		memory["search"] = PlatformOpenAIEmbeddingMemorySearch(c.id, lookup)
		patched++
	}
	if patched == 0 {
		return false
	}
	logFn(fmt.Sprintf("memory search embeddings configured for %d agent(s)", patched))
	return true
}

func cloneWithoutUnsafeKeys(source map[string]any) map[string]any {
	out := make(map[string]any, len(source))
	for k, v := range source {
		if protoPollutionKeys[k] {
			continue
		}
		out[k] = cloneValueWithoutUnsafeKeys(v)
	}
	return out
}

func cloneValueWithoutUnsafeKeys(val any) any {
	switch typed := val.(type) {
	case map[string]any:
		return cloneWithoutUnsafeKeys(typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = cloneValueWithoutUnsafeKeys(item)
		}
		return out
	default:
		return val
	}
}

func mergeMissingInto(target, source map[string]any) {
	for k, srcVal := range source {
		if srcVal == nil || protoPollutionKeys[k] {
			continue
		}
		tgtVal, exists := target[k]
		if !exists || tgtVal == nil {
			target[k] = srcVal
			continue
		}
		tgtMap, okT := tgtVal.(map[string]any)
		srcMap, okS := srcVal.(map[string]any)
		if okT && tgtMap != nil && okS && srcMap != nil {
			mergeMissingInto(tgtMap, srcMap)
		}
	}
}

func ApplyMemorySearchSchemaPatch(config map[string]any, logFn func(string)) bool {
	if logFn == nil {
		logFn = func(string) {}
	}
	agents := objectProperty(config, "agents")
	if agents == nil {
		return false
	}
	var candidates []map[string]any
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			if rec, ok := item.(map[string]any); ok && rec != nil {
				candidates = append(candidates, rec)
			}
		}
	}
	if entries := objectProperty(agents, "entries"); entries != nil {
		for _, item := range entries {
			if rec, ok := item.(map[string]any); ok && rec != nil {
				candidates = append(candidates, rec)
			}
		}
	}
	migrated := 0
	for _, entry := range candidates {
		legacyRaw, exists := entry["memorySearch"]
		if !exists {
			continue
		}
		legacy, ok := legacyRaw.(map[string]any)
		if !ok || legacy == nil {
			continue
		}
		memory := ensureNullishObjectProperty(entry, "memory")
		if memory == nil {
			logFn("left legacy agent memorySearch unchanged because memory is not an object")
			continue
		}
		cloned := cloneWithoutUnsafeKeys(legacy)
		existingSearch, ok := memory["search"].(map[string]any)
		if !ok || existingSearch == nil {
			memory["search"] = cloned
		} else {
			mergeMissingInto(existingSearch, cloned)
		}
		delete(entry, "memorySearch")
		migrated++
	}
	if migrated == 0 {
		return false
	}
	logFn(fmt.Sprintf("migrated legacy memorySearch for %d agent(s)", migrated))
	return true
}

func applyPlatformModelAllowlist(config map[string]any, lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !ShouldMaterializeAnthropicBrokerProfiles(lookup) {
		return false
	}
	agents := objectProperty(config, "agents")
	defaults := ensureNullishObjectProperty(agents, "defaults")
	models := ensureNullishObjectProperty(defaults, "models")
	if models == nil {
		return false
	}
	hasOpenRouter := strings.TrimSpace(lookup("OPENROUTER_BASE_URL")) != ""
	hasOpenAI := strings.TrimSpace(lookup("PLATFORM_OPENAI_BASE_URL")) != ""
	hasVertex := strings.TrimSpace(lookup("PLATFORM_VERTEX_BASE_URL")) != ""
	hasMeta := strings.TrimSpace(lookup("PLATFORM_META_BASE_URL")) != ""
	changed := false
	for _, ref := range PlatformModelRefs() {
		if strings.HasPrefix(ref, OpenRouterPlatformProviderID+"/") && !hasOpenRouter {
			continue
		}
		if strings.HasPrefix(ref, OpenAIPlatformProviderID+"/") && !hasOpenAI {
			continue
		}
		if strings.HasPrefix(ref, VertexPlatformProviderID+"/") && !hasVertex {
			continue
		}
		if strings.HasPrefix(ref, MetaPlatformProviderID+"/") && !hasMeta {
			continue
		}
		if _, exists := models[ref]; exists {
			continue
		}
		models[ref] = CanonicalUserModelDefinition(ref)
		changed = true
	}
	return changed
}

func isLegacyGCPSecretResolverProvider(name string, provider map[string]any) bool {
	if name != "gcp-secret-manager" || provider["source"] != "exec" || provider["command"] != "/usr/local/bin/node" {
		return false
	}
	args, ok := provider["args"].([]any)
	return ok && len(args) == 1 && args[0] == "/octogee/scripts/secret-resolver.mjs"
}

func ApplyOpenClawBeta5CompatibilityPatch(config map[string]any, logFn func(string)) bool {
	if logFn == nil {
		logFn = func(string) {}
	}
	changed := false
	if meta := objectProperty(config, "meta"); meta != nil {
		if _, exists := meta["lastTouchedAt"]; exists {
			delete(meta, "lastTouchedAt")
			changed = true
			logFn("removed meta.lastTouchedAt (unsupported by OpenClaw 2026.7.2-beta.5)")
		}
	}
	if commands := objectProperty(config, "commands"); commands != nil {
		if _, exists := commands["ownerDisplay"]; exists {
			delete(commands, "ownerDisplay")
			changed = true
			logFn("removed commands.ownerDisplay (unsupported by OpenClaw 2026.7.2-beta.5)")
		}
	}
	providers := objectProperty(objectProperty(config, "secrets"), "providers")
	if providers == nil {
		return changed
	}
	for name, rawProvider := range providers {
		provider, ok := rawProvider.(map[string]any)
		if !ok || provider == nil {
			continue
		}
		if isLegacyGCPSecretResolverProvider(name, provider) {
			provider["command"] = "/octogee/scripts/secret-resolver.mjs"
			delete(provider, "args")
			changed = true
			logFn("migrated secrets.providers.gcp-secret-manager to the node-owned resolver executable")
		}
		if _, exists := provider["allowInsecurePath"]; exists {
			delete(provider, "allowInsecurePath")
			changed = true
			logFn(fmt.Sprintf("removed secrets.providers.%s.allowInsecurePath (unsupported by OpenClaw 2026.7.2-beta.5)", name))
		}
	}
	return changed
}

func ApplyTypingModeDefault(config map[string]any, logFn func(string)) bool {
	if logFn == nil {
		logFn = func(string) {}
	}
	agents := ensureNullishObjectProperty(config, "agents")
	defaults := ensureNullishObjectProperty(agents, "defaults")
	if defaults == nil {
		logFn("left agents.defaults.typingMode unset because agents.defaults is not an object")
		return false
	}
	if current, ok := defaults["typingMode"].(string); ok && len(current) > 0 {
		return false
	}
	defaults["typingMode"] = "instant"
	logFn(`set agents.defaults.typingMode = "instant" (typing starts when the message arrives)`)
	return true
}

func ApplyVerboseDefault(config map[string]any, logFn func(string)) bool {
	if logFn == nil {
		logFn = func(string) {}
	}
	agents := ensureNullishObjectProperty(config, "agents")
	defaults := ensureNullishObjectProperty(agents, "defaults")
	if defaults == nil {
		logFn("left agents.defaults.verboseDefault unset because agents.defaults is not an object")
		return false
	}
	if defaults["verboseDefault"] == "off" {
		return false
	}
	defaults["verboseDefault"] = "off"
	logFn(`set agents.defaults.verboseDefault = "off" (the Mattermost draft and Activity carry tool progress)`)
	return true
}

func ApplyConsoleLoggingStylePatch(config map[string]any, logFn func(string)) bool {
	if logFn == nil {
		logFn = func(string) {}
	}
	logging := ensureNullishObjectProperty(config, "logging")
	if logging == nil {
		logFn("left logging.consoleStyle unset because logging is not an object")
		return false
	}
	if logging["consoleStyle"] == "json" {
		return false
	}
	logging["consoleStyle"] = "json"
	logFn(`set logging.consoleStyle = "json" (structured single-line JSON console logs)`)
	return true
}

func applyWorkspaceIdentityBootstrapPolicy(config map[string]any, lookup func(string) string, logFn func(string)) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !ShouldMaterializeAnthropicBrokerProfiles(lookup) {
		return false
	}
	agents := ensureNullishObjectProperty(config, "agents")
	defaults := ensureNullishObjectProperty(agents, "defaults")
	if defaults == nil {
		return false
	}
	current, exists := defaults["skipOptionalBootstrapFiles"]
	var list []any
	if exists {
		arr, ok := current.([]any)
		if !ok {
			return false
		}
		for _, item := range arr {
			if item == "IDENTITY.md" {
				return false
			}
		}
		list = append(list, arr...)
	}
	list = append(list, "IDENTITY.md")
	defaults["skipOptionalBootstrapFiles"] = list
	if logFn != nil {
		logFn("left IDENTITY.md creation to authored workspace identity restoration")
	}
	return true
}

func ApplyAgentStoreDatabasePatch(config map[string]any, lookup func(string) string, stateStore runtimerestore.LocalStateStoreKind) (bool, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !ShouldMaterializeAnthropicBrokerProfiles(lookup) {
		return false, nil
	}
	current := objectProperty(config, "database")
	if current == nil {
		current = map[string]any{}
	}
	families := objectProperty(current, "families")
	var sqliteFamily string
	if stateStore == runtimerestore.StateStoreSQLite {
		sqliteFamily = "state"
	} else if _, hasDB := config["database"]; hasDB {
		for _, family := range storeFamilies {
			var override any
			if famObj := objectProperty(families, family); famObj != nil {
				override = famObj["engine"]
			}
			effective := override
			if effective == nil {
				effective = current["engine"]
			}
			if effective == nil {
				effective = "sqlite"
			}
			if effective != "postgres" {
				sqliteFamily = family
				break
			}
		}
	}
	if sqliteFamily != "" {
		return false, &GatewayStoreMigrationRequiredError{Family: sqliteFamily}
	}
	next := make(map[string]any, len(current)+2)
	for k, v := range current {
		if k != "families" {
			next[k] = v
		}
	}
	currentPG := objectProperty(current, "postgres")
	nextPG := make(map[string]any, len(currentPG)+2)
	for k, v := range currentPG {
		nextPG[k] = v
	}
	nextPG["connection"] = map[string]any{
		"source":   "env",
		"provider": "default",
		"id":       "OPENCLAW_AGENT_STORE_DSN",
	}
	nextPG["schemaPrefix"] = "octogee"
	next["engine"] = "postgres"
	next["postgres"] = nextPG
	if sysconfig.JSONEqual(current, next) {
		return false, nil
	}
	config["database"] = next
	return true, nil
}

type PatchOptions struct {
	StateStore runtimerestore.LocalStateStoreKind
}

func ApplyPreBootPatches(config map[string]any, lookup func(string) string, logFn func(string), opts PatchOptions) (bool, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	isolatedGateway := identity.IsIsolatedGatewayClassValue(strings.TrimSpace(lookup("GATEWAY_CLASS")))
	changed := false

	c, err := ApplyAgentStoreDatabasePatch(config, lookup, opts.StateStore)
	if err != nil {
		return false, err
	}
	if c {
		changed = true
	}
	if applyWorkspaceIdentityBootstrapPolicy(config, lookup, logFn) {
		changed = true
	}
	if ApplyOpenClawBeta5CompatibilityPatch(config, logFn) {
		changed = true
	}
	if RemoveRetiredCompactionMode(config) {
		changed = true
	}
	if !isolatedGateway && removeSharedToolProfile(config) {
		changed = true
	}
	mmChanged, err := ApplyMattermostPreBootPatches(config, lookup, logFn)
	if err != nil {
		return false, err
	}
	if mmChanged {
		changed = true
	}
	if ApplySharedGatewayAllowlistPatch(config, lookup, logFn) {
		changed = true
	}
	routingChanged, err := ApplySharedMattermostRoutingSafetyPatch(config, lookup, logFn)
	if err != nil {
		return false, err
	}
	if routingChanged {
		changed = true
	}
	browserChanged, err := ApplyOpenClawComputerBrowserConfig(config, lookup)
	if err != nil {
		return false, err
	}
	if browserChanged {
		changed = true
	}
	approvalChanged, err := ApplyConnectorApprovalDelivery(config)
	if err != nil {
		return false, err
	}
	if approvalChanged {
		changed = true
	}
	if ApplyAnthropicBaseUrlPatch(config, lookup, logFn) {
		changed = true
	}
	if applyPlatformBrokerProviderPatch(config, lookup) {
		changed = true
	}
	if applyPlatformModelAllowlist(config, lookup) {
		changed = true
	}
	if ApplyMemorySearchPlatformEmbeddingsPatch(config, lookup, logFn) {
		changed = true
	}
	if ApplyMemorySearchSchemaPatch(config, logFn) {
		changed = true
	}
	if isolatedGateway {
		bmChanged, err := applyBuilderMemoryDefaults(config)
		if err != nil {
			return false, err
		}
		if bmChanged {
			changed = true
		}
	}
	if ApplyTypingModeDefault(config, logFn) {
		changed = true
	}
	if ApplyVerboseDefault(config, logFn) {
		changed = true
	}
	if ApplyConsoleLoggingStylePatch(config, logFn) {
		changed = true
	}
	return changed, nil
}

func SlugFromManagedAgentID(agentID string) string {
	m := slugFromCoachIDRe.FindStringSubmatch(agentID)
	if m == nil {
		return ""
	}
	return m[1]
}

func PickSoleTenantSlug(agentIDs []string) string {
	slugs := make(map[string]bool)
	for _, id := range agentIDs {
		if slug := SlugFromManagedAgentID(id); slug != "" {
			slugs[slug] = true
		}
	}
	if len(slugs) != 1 {
		return ""
	}
	for slug := range slugs {
		return slug
	}
	return ""
}

func cleanGitconfigValue(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

func BuildGitconfigContent(name, email string) string {
	return strings.Join([]string{
		"# Octogee-managed first-boot gitconfig seed.",
		"# Subsequent boots leave this file alone — edit freely.",
		"[user]",
		"\tname = " + name,
		"\temail = " + email,
		"[push]",
		"\tautoSetupRemote = true",
		"[init]",
		"\tdefaultBranch = main",
		"",
	}, "\n")
}

type GitIdentityDeps struct {
	GitconfigPath string
	AgentIDs      []string
	FileExists    func(string) (bool, error)
	WriteFile     func(string, string) error
	LogFn         func(string)
}

func HydrateGitIdentity(deps GitIdentityDeps) bool {
	logFn := deps.LogFn
	if logFn == nil {
		logFn = func(string) {}
	}
	alreadyPresent := false
	if deps.FileExists != nil {
		exists, err := deps.FileExists(deps.GitconfigPath)
		if err != nil {
			logFn(fmt.Sprintf("gitconfig: fileExists check threw — treating as absent and proceeding: %s", err.Error()))
		} else {
			alreadyPresent = exists
		}
	}
	if alreadyPresent {
		return false
	}
	slug := PickSoleTenantSlug(deps.AgentIDs)
	cleanSlug := cleanGitconfigValue(slug)
	name := fallbackGitName
	email := fallbackGitLocal + "@" + fallbackGitEmailDomain
	if cleanSlug != "" {
		name = cleanSlug
		email = cleanSlug + "@" + fallbackGitEmailDomain
	}
	content := BuildGitconfigContent(name, email)
	if err := deps.WriteFile(deps.GitconfigPath, content); err != nil {
		logFn(fmt.Sprintf("WARN: failed to write %s — %s (boot continues)", deps.GitconfigPath, err.Error()))
		return false
	}
	suffix := " (no single tenant — generic identity)"
	if slug != "" {
		suffix = fmt.Sprintf(" (slug=%s)", slug)
	}
	logFn(fmt.Sprintf("gitconfig: seeded %s for %s <%s>%s", deps.GitconfigPath, name, email, suffix))
	return true
}

func WriteConfigAtomically(configPath string, config any) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(config); err != nil {
		return err
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return atomicfile.WriteFileStrictAtomically(configPath, data, 0o600)
}

func MaterializeBrokerProfilesBeforeBoot(
	ctx context.Context,
	config map[string]any,
	lookup func(string) string,
	sweep func(context.Context, []string) BrokerProfileSweepResult,
	logFn func(string),
) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	if !ShouldMaterializeAnthropicBrokerProfiles(lookup) {
		return
	}
	if identity.IsIsolatedGatewayClassValue(strings.TrimSpace(lookup("GATEWAY_CLASS"))) {
		logFn("model-ready: Isolated gateway broker profiles are materialized by the post-boot sweep")
		return
	}
	res := sweep(ctx, sysconfig.AgentIDsFromConfigMap(config))
	if res.Materialized > 0 {
		logFn(fmt.Sprintf("model-ready broker profiles materialized for %d agent(s)", res.Materialized))
	}
	if len(res.Deferred) > 0 {
		logFn(fmt.Sprintf("model-ready: broker profile deferred for %d agent(s) until openclaw can accept the secrets apply", len(res.Deferred)))
	}
}

func PrepareHeldCandidateConfig(templatePath, stateRoot string, lookup func(string) string, logFn func(string)) (map[string]any, error) {
	raw, err := os.ReadFile(templatePath)
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil || config == nil {
		return nil, fmt.Errorf("invalid held builder template: %s", templatePath)
	}
	if sessions := objectProperty(objectProperty(config, "tools"), "sessions"); sessions != nil && sessions["visibility"] == "self" {
		delete(sessions, "visibility")
	}
	if _, err := ApplyPreBootPatches(config, lookup, logFn, PatchOptions{StateStore: runtimerestore.StateStoreAbsent}); err != nil {
		return nil, err
	}
	agentLookup := func(k string) string {
		if k == "OPENCLAW_DIR" {
			return stateRoot
		}
		if lookup != nil {
			return lookup(k)
		}
		return ""
	}
	anchor := BuildSafeDefaultAgent(agentLookup)
	delete(anchor, "id")
	agents := ensureNullishObjectProperty(config, "agents")
	if agents == nil {
		return nil, errors.New("Fresh Builder template has invalid agents")
	}
	delete(agents, "list")
	agents["ownership"] = "explicit"
	agents["entries"] = map[string]any{SafeDefaultAgentID: anchor}
	defaults := ensureNullishObjectProperty(agents, "defaults")
	if defaults == nil {
		return nil, errors.New("Fresh Builder template has invalid agent defaults")
	}
	defaults["authInheritance"] = map[string]any{"agentId": SafeDefaultAgentID}
	defaults["systemAgent"] = map[string]any{"agentId": SafeDefaultAgentID}
	config["bindings"] = []any{}
	channels := ensureNullishObjectProperty(config, "channels")
	if channels == nil {
		return nil, errors.New("Fresh Builder template has an invalid channel")
	}
	for _, rawCh := range channels {
		ch, ok := rawCh.(map[string]any)
		if !ok || ch == nil {
			return nil, errors.New("Fresh Builder template has an invalid channel")
		}
		ch["enabled"] = false
		accounts := ensureNullishObjectProperty(ch, "accounts")
		if accounts == nil {
			return nil, errors.New("Fresh Builder template has an invalid account")
		}
		for _, rawAcct := range accounts {
			acct, ok := rawAcct.(map[string]any)
			if !ok || acct == nil {
				return nil, errors.New("Fresh Builder template has an invalid account")
			}
			acct["enabled"] = false
		}
	}
	cron := ensureNullishObjectProperty(config, "cron")
	if cron == nil {
		return nil, errors.New("Fresh Builder template has invalid cron configuration")
	}
	cron["enabled"] = false
	if talk := objectProperty(config, "talk"); talk != nil {
		talk["agentId"] = SafeDefaultAgentID
	}
	return config, nil
}

func seedHeldCandidate(ctx context.Context, template string, lookup func(string) string, logFn func(string)) error {
	stateRoot := runtimerestore.OpenClawStateRoot(lookup)
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil || slug == "" || lookup("GATEWAY_RUNTIME_KIND") != "gce-vm" {
		return errors.New("Held Builder seed requires its candidate VM claim")
	}
	disabled, err := sysconfiglease.IsSystemConfigWatchDisabled(stateRoot, slug)
	if err != nil {
		return err
	}
	cfgPath := OpenClawConfigPath(lookup)
	if disabled {
		if _, statErr := os.Stat(cfgPath); statErr != nil {
			return errors.New("Held Builder seed lost its runtime configuration")
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		return err
	}
	cfg, err := PrepareHeldCandidateConfig(template, stateRoot, lookup, logFn)
	if err != nil {
		return err
	}
	if err := WriteConfigAtomically(cfgPath, cfg); err != nil {
		return err
	}
	_, err = sysconfiglease.DisableSystemConfigWatch(ctx, stateRoot, slug, sysconfiglease.WatchFenceOptions{
		RuntimeProjection: true,
	})
	return err
}

type Dependencies struct {
	LookupEnv        func(string) string
	Logger           *servicelogger.Logger
	InspectStoreKind func(ctx context.Context, file string) (runtimerestore.LocalStateStoreKind, error)
	SweepProfiles    func(ctx context.Context, agentIDs []string) BrokerProfileSweepResult
}

func Execute(ctx context.Context, args []string, deps Dependencies) error {
	lookup := deps.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logger := deps.Logger
	if logger == nil {
		logger = servicelogger.New("pre-boot-config")
	}
	logFn := func(msg string) {
		logger.Info(msg)
	}

	deferMigration := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--durable-rebuild-template" {
			if i+1 >= len(args) || args[i+1] == "" {
				return errors.New("Held Builder startup requires a configuration template")
			}
			return seedHeldCandidate(ctx, args[i+1], lookup, logFn)
		}
		if args[i] == "--defer-builder-store-migration" {
			deferMigration = true
		}
	}

	cfgPath := OpenClawConfigPath(lookup)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			logFn("No openclaw.json found — skipping pre-boot config")
			return nil
		}
		return err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return err
	}
	config, ok := parsed.(map[string]any)
	if !ok || config == nil {
		return errors.New("openclaw.json must be a JSON object")
	}

	stateRoot := runtimerestore.OpenClawStateRoot(lookup)
	inspectStore := deps.InspectStoreKind
	if inspectStore == nil {
		inspectStore = func(c context.Context, file string) (runtimerestore.LocalStateStoreKind, error) {
			return runtimerestore.InspectLocalStateStoreKind(c, runtimerestore.NodeAnchorOps{}, file)
		}
	}
	stateStore, err := inspectStore(ctx, runtimerestore.LocalStateStorePath(stateRoot))
	if err != nil {
		return err
	}
	if runtimerestore.ClusterIsolatedGateway(lookup) {
		switch stateStore {
		case runtimerestore.StateStoreAbsent:
			logFn("User state family on PostgreSQL (fresh store)")
		case runtimerestore.StateStoreAnchor:
			logFn("User state family on PostgreSQL (anchor present)")
		case runtimerestore.StateStoreSQLite:
			logFn("Retained SQLite state requires the native PostgreSQL port before startup")
		}
	}

	changed, err := ApplyPreBootPatches(config, lookup, logFn, PatchOptions{StateStore: stateStore})
	if err != nil {
		var migErr *GatewayStoreMigrationRequiredError
		if deferMigration && identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) && errors.As(err, &migErr) {
			logFn("User stores require migration; preserving config for the held supervisor (startup remains blocked)")
			return nil
		}
		return err
	}
	if changed {
		if err := WriteConfigAtomically(cfgPath, config); err != nil {
			return err
		}
		logFn("openclaw.json patched (env / stale-key cleanup)")
	} else {
		logFn("no changes needed")
	}

	sweepFn := deps.SweepProfiles
	if sweepFn == nil {
		catalogOpts := PlatformBrokerCatalogOpts(lookup)
		sweepFn = func(c context.Context, agentIDs []string) BrokerProfileSweepResult {
			return MaterializeBrokerProfilesForAgents(c, agentIDs, BrokerProfileSweepOptions{
				LogFn:      logFn,
				OpenRouter: catalogOpts.OpenRouter,
				OpenAI:     catalogOpts.OpenAI,
				Vertex:     catalogOpts.Vertex,
				Meta:       catalogOpts.Meta,
			})
		}
	}
	MaterializeBrokerProfilesBeforeBoot(ctx, config, lookup, sweepFn, logFn)

	homeDir := lookup("HOME")
	if homeDir == "" {
		homeDir = "/home/node"
	}
	HydrateGitIdentity(GitIdentityDeps{
		GitconfigPath: filepath.Join(homeDir, ".gitconfig"),
		AgentIDs:      sysconfig.AgentIDsFromConfigMap(config),
		FileExists: func(p string) (bool, error) {
			_, err := os.Stat(p)
			if err == nil {
				return true, nil
			}
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		},
		WriteFile: func(p, c string) error {
			return os.WriteFile(p, []byte(c), 0o644)
		},
		LogFn: logFn,
	})
	return nil
}

func Run(args []string) int {
	logger := servicelogger.New("pre-boot-config")
	if err := Execute(context.Background(), args, Dependencies{Logger: logger}); err != nil {
		logger.Error("[pre-boot] Fatal: " + err.Error())
		return 1
	}
	return 0
}

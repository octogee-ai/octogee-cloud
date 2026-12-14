package sysconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/giteabroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	acceptedHeadUnavailable = "accepted-head-unavailable"
	validationRestoreFailed = "validation-restore-failed"
	legacyImplicitAgentID   = "main"
	SafeDefaultAgentID      = "octogee-unmatched-route"
	computerSkillsDir       = "/opt/octogee/skills/computer"
	hobbyComputerSkillsDir  = "/opt/octogee/skills/computer-x11"
)

var (
	heldRuntimeConfigFileRe = regexp.MustCompile(`^openclaw\.json(?:\.bak(?:\.\d+)?|\.last-good)?$`)
	desktopTools            = []string{"browser", "computer", "nodes", "file-transfer", "ollama"}
	isolatedBrowserDefaults = map[string]any{
		"enabled":         true,
		"defaultProfile":  "openclaw",
		"headless":        true,
		"noSandbox":       true,
		"evaluateEnabled": true,
		"executablePath":  "/usr/bin/chromium",
	}
	platformDrivenCheckpointSources = map[CommitSource]bool{
		CommitSourceMigrationCheckpoint: true,
		CommitSourceMigrationRestore:    true,
		CommitSourceBootMigration:       true,
		CommitSourceRecovery:            true,
	}
)

type RestoreResult struct {
	Skipped    string
	Seeded     bool
	Restored   bool
	ConfigPath string
}

type SyncResult struct {
	Skipped              string
	Committed            bool
	Pushed               bool
	Pending              bool
	ProcessedFingerprint string
	Rejected             bool
	ErrorCode            string
	PolicyPaths          []string
	AcceptedCommit       string
	ConfigHash           string
}

type AuditResult struct {
	State         State
	NeedsSync     bool
	Head          string
	RemoteHead    string
	HeadTree      string
	IndexTree     string
	WorktreeDirty bool
	ConfigHash    string
	ErrorCode     string
}

type RestoreOptions struct {
	OpenClawDir    string
	TemplatePath   string
	LookupEnv      func(string) string
	Log            func(string)
	Broker         *giteabroker.Client
	GitExec        GitExecFn
	Recover        func(RecoveryOptions) RecoveryResult
	ValidateConfig func(configPath string) error
	ReadCommitBlob ReadCommitBlobFn
}

type SyncOptions struct {
	OpenClawDir          string
	Now                  func() time.Time
	Log                  func(string)
	Broker               *giteabroker.Client
	GitExec              GitExecFn
	SetRepoSshCommand    func(repoDir, slug string) error
	UserSshKeyPath       func(slug string) string
	ValidateConfig       func(configPath string) error
	DurablePolicy        bool
	LookupEnv            func(string) string
	Source               CommitSource
	LockHeld             bool
	ReadCommitBlob       ReadCommitBlobFn
	ExpectedRemoteCommit string
	ConvergeRemoteCommit func(RemoteConvergenceOptions) RemoteConvergenceResult
}

type AuditOptions struct {
	OpenClawDir    string
	Broker         *giteabroker.Client
	GitExec        GitExecFn
	UserSshKeyPath func(slug string) string
	LookupEnv      func(string) string
}

type SystemConfigCheckpointError struct {
	Result SyncResult
}

func (e *SystemConfigCheckpointError) Error() string {
	code := e.Result.ErrorCode
	if code == "" {
		code = e.Result.Skipped
	}
	if code == "" {
		code = acceptedHeadUnavailable
	}
	return "durable system config checkpoint failed: " + code
}

func marshalCleanIndentedJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func fingerprintContents(contents []byte) string {
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:])
}

func remoteURLForSlug(slug string, lookup func(string) string) string {
	url, err := giteabroker.GiteaHTTPRemoteURL(lookup, giteabroker.WorkspaceGiteaOrg(slug), giteabroker.SystemConfigRepoName())
	if err != nil {
		return ""
	}
	return url
}

func hasReadOnlyToken(broker *giteabroker.Client, slug string) bool {
	if broker == nil {
		return false
	}
	return giteabroker.IsReadOnlyGiteaHTTPToken(broker.CachedHTTPToken(slug))
}

func resolveEnvLookup(lookup func(string) string) func(string) string {
	if lookup != nil {
		return lookup
	}
	return os.Getenv
}

func resolveLogFn(logFn func(string)) func(string) {
	if logFn != nil {
		return logFn
	}
	return func(string) {}
}

func resolveTemplatesDir(lookup func(string) string) string {
	if explicit := strings.TrimSpace(lookup("OCTOGEE_TEMPLATES_DIR")); explicit != "" {
		return explicit
	}
	return "/octogee/templates"
}

func DefaultSystemConfigTemplatePath(lookup func(string) string) string {
	lookup = resolveEnvLookup(lookup)
	gatewayDir := filepath.Join(resolveTemplatesDir(lookup), "..", "gateway")
	if identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		return filepath.Join(gatewayDir, "openclaw.isolated.template.json")
	}
	return filepath.Join(gatewayDir, "openclaw.template.json")
}

func remoteHeadFromLsRemote(output string, ok bool) string {
	if !ok {
		return ""
	}
	fields := strings.Fields(strings.TrimSpace(output))
	if len(fields) == 0 {
		return ""
	}
	if gitSHARe.MatchString(fields[0]) {
		return fields[0]
	}
	return ""
}

func readTrackedConfigObject(contents string) map[string]any {
	obj, err := parseJSONObject([]byte(contents))
	if err != nil {
		return nil
	}
	return obj
}

func readSystemConfigMetadata(filePath string) (map[string]any, error) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("[system_config] invalid system_config metadata at %s", filePath)
	}
	if err := AssertSystemConfigMetadata(string(raw)); err != nil {
		return nil, fmt.Errorf("[system_config] invalid system_config metadata at %s", filePath)
	}
	obj, err := parseJSONObject(raw)
	if err != nil {
		return nil, fmt.Errorf("[system_config] invalid system_config metadata at %s", filePath)
	}
	return obj, nil
}

func recordString(rec map[string]any, key string) string {
	if rec == nil {
		return ""
	}
	s, _ := rec[key].(string)
	return s
}

func legacyMacAgentIDs(lookup func(string) string) map[string]bool {
	ids := map[string]bool{
		"${OPERATOR_AGENT_ID}":      true,
		"octogee-ops-${GATEWAY_ID}": true,
	}
	slug, _ := identity.UserClaimSlug(lookup)
	for _, val := range []string{
		lookup("OPERATOR_AGENT_ID"),
		lookup("GATEWAY_ID"),
		slug,
		lookup("OPERATOR_AGENT_SLUG"),
	} {
		if val == "" {
			continue
		}
		if strings.HasPrefix(val, "octogee-ops-") {
			ids[val] = true
		} else {
			ids["octogee-ops-"+val] = true
		}
	}
	return ids
}

func isLegacyMacAgent(agent map[string]any, exactIDs map[string]bool) bool {
	id := recordString(agent, "id")
	if exactIDs[id] {
		return true
	}
	ident, _ := agent["identity"].(map[string]any)
	return strings.HasPrefix(id, "octogee-ops-") &&
		recordString(ident, "name") == "Mac" &&
		recordString(agent, "workspace") == "/home/node/.openclaw/workspace/ops"
}

func removeLegacyMacAgents(agents map[string]any, lookup func(string) string) (bool, map[string]bool) {
	removed := map[string]bool{}
	exactIDs := legacyMacAgentIDs(lookup)
	changed := false
	if agents == nil {
		return false, removed
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		for id, val := range entries {
			agent, ok := val.(map[string]any)
			if !ok || agent == nil {
				continue
			}
			probe := cloneMap(agent)
			probe["id"] = id
			if !isLegacyMacAgent(probe, exactIDs) {
				continue
			}
			delete(entries, id)
			removed[id] = true
			changed = true
		}
	}
	if list, ok := agents["list"].([]any); ok {
		kept := make([]any, 0, len(list))
		for _, item := range list {
			agent, ok := item.(map[string]any)
			if !ok || agent == nil || !isLegacyMacAgent(agent, exactIDs) {
				kept = append(kept, item)
				continue
			}
			if id := recordString(agent, "id"); id != "" {
				removed[id] = true
			}
		}
		if len(kept) != len(list) {
			agents["list"] = kept
			changed = true
		}
	}
	return changed, removed
}

func removeLegacyMacBindings(config map[string]any, legacyIDs map[string]bool) bool {
	list, ok := config["bindings"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(list))
	for _, item := range list {
		binding, ok := item.(map[string]any)
		if !ok || binding == nil || !legacyIDs[recordString(binding, "agentId")] {
			kept = append(kept, item)
		}
	}
	if len(kept) == len(list) {
		return false
	}
	config["bindings"] = kept
	return true
}

func removeLegacyMattermostConfig(config map[string]any) bool {
	channels, _ := config["channels"].(map[string]any)
	mm, _ := channels["mattermost"].(map[string]any)
	accounts, _ := mm["accounts"].(map[string]any)
	defAcc, _ := accounts["default"].(map[string]any)
	cmds, _ := defAcc["commands"].(map[string]any)

	removeDefaultAccount := mm != nil && mm["defaultAccount"] == "default" &&
		defAcc != nil && defAcc["botToken"] == "${MM_BOT_TOKEN}" &&
		len(defAcc) == 2 && cmds != nil && cmds["native"] == false && len(cmds) == 1

	defaultChanged := false
	if removeDefaultAccount && accounts != nil {
		if _, exists := accounts["default"]; exists {
			delete(accounts, "default")
			defaultChanged = true
		}
	}
	if removeDefaultAccount && mm != nil && mm["defaultAccount"] == "default" {
		delete(mm, "defaultAccount")
		defaultChanged = true
	}
	tokenChanged := false
	if mm != nil {
		for _, key := range []string{"botToken", "token"} {
			if mm[key] == "${MM_BOT_TOKEN}" {
				delete(mm, key)
				tokenChanged = true
			}
		}
	}
	return defaultChanged || tokenChanged
}

func rosterAgentEntry(agents map[string]any, agentID string) map[string]any {
	if agents == nil {
		return nil
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		entry, _ := entries[agentID].(map[string]any)
		return entry
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			rec, ok := item.(map[string]any)
			if ok && rec != nil && rec["id"] == agentID {
				return rec
			}
		}
	}
	return nil
}

func selectUserDefaultAgent(agents map[string]any, lookup func(string) string) bool {
	slug, _ := identity.UserClaimSlug(lookup)
	if slug == "" || agents == nil || agents["ownership"] == "explicit" {
		return false
	}
	defAgent := rosterAgentEntry(agents, "octogee-"+slug+"-coach")
	if defAgent == nil || defAgent["default"] == true {
		return false
	}
	defAgent["default"] = true
	return true
}

func RemoveLegacyMacConfig(config map[string]any, lookup func(string) string) bool {
	lookup = resolveEnvLookup(lookup)
	agents, _ := config["agents"].(map[string]any)
	removedChanged, removedIDs := removeLegacyMacAgents(agents, lookup)
	bindingIDs := legacyMacAgentIDs(lookup)
	for id := range removedIDs {
		bindingIDs[id] = true
	}
	bindingsChanged := removeLegacyMacBindings(config, bindingIDs)
	mmChanged := removeLegacyMattermostConfig(config)
	userDefaultChanged := selectUserDefaultAgent(agents, lookup)
	return removedChanged || bindingsChanged || mmChanged || userDefaultChanged
}

func RemoveLegacyMacState(openclawDir string, lookup func(string) string) {
	lookup = resolveEnvLookup(lookup)
	for agentID := range legacyMacAgentIDs(lookup) {
		if !strings.HasPrefix(agentID, "octogee-ops-") || strings.Contains(agentID, "${") {
			continue
		}
		_ = os.RemoveAll(filepath.Join(openclawDir, "agents", agentID))
		for _, suffix := range []string{".sqlite", ".sqlite-wal", ".sqlite-shm"} {
			_ = os.Remove(filepath.Join(openclawDir, "memory", agentID+suffix))
		}
	}
}

func deleteWhenExactly(rec map[string]any, key string, expected any) bool {
	if rec == nil {
		return false
	}
	val, exists := rec[key]
	if !exists || !jsonEqual(val, expected) {
		return false
	}
	delete(rec, key)
	return true
}

func deleteWhenEmpty(parent map[string]any, key string) {
	if parent == nil {
		return
	}
	child, ok := parent[key].(map[string]any)
	if ok && child != nil && len(child) == 0 {
		delete(parent, key)
	}
}

func withoutTools(val any, removed []string) ([]any, bool) {
	arr, ok := val.([]any)
	if !ok {
		return nil, false
	}
	remSet := make(map[string]bool, len(removed))
	for _, r := range removed {
		remSet[r] = true
	}
	out := make([]any, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || !remSet[s] {
			out = append(out, item)
		}
	}
	return out, len(out) != len(arr)
}

func liftHostCodeToolFences(tools map[string]any) bool {
	if tools == nil {
		return false
	}
	changed := false
	if next, ch := withoutTools(tools["deny"], userCodeDeniedTools); ch {
		changed = true
		if len(next) == 0 {
			delete(tools, "deny")
		} else {
			tools["deny"] = next
		}
	}
	fsMap, _ := tools["fs"].(map[string]any)
	sessMap, _ := tools["sessions"].(map[string]any)
	exactRemovals := []struct {
		target   map[string]any
		key      string
		expected any
	}{
		{tools, "allow", toAnySlice(sharedCoachAllowedTools())},
		{tools, "exec", map[string]any{"mode": "deny"}},
		{tools, "elevated", map[string]any{"enabled": false}},
		{fsMap, "workspaceOnly", true},
		{sessMap, "visibility", "self"},
	}
	for _, item := range exactRemovals {
		if deleteWhenExactly(item.target, item.key, item.expected) {
			changed = true
		}
	}
	deleteWhenEmpty(tools, "fs")
	deleteWhenEmpty(tools, "sessions")
	subagents, _ := tools["subagents"].(map[string]any)
	subagentTools, _ := subagents["tools"].(map[string]any)
	if subagentTools != nil {
		if next, ch := withoutTools(subagentTools["deny"], []string{"exec", "process"}); ch {
			changed = true
			if len(next) == 0 {
				delete(subagentTools, "deny")
			} else {
				subagentTools["deny"] = next
			}
		}
	}
	deleteWhenEmpty(subagents, "tools")
	deleteWhenEmpty(tools, "subagents")
	return changed
}

func liftUserDefaultAgentToolFences(config map[string]any, lookup func(string) string) bool {
	slug, _ := identity.UserClaimSlug(lookup)
	if slug == "" {
		return false
	}
	agents, _ := config["agents"].(map[string]any)
	defAgent := rosterAgentEntry(agents, "octogee-"+slug+"-coach")
	if defAgent == nil {
		return false
	}
	tools, _ := defAgent["tools"].(map[string]any)
	changed := liftHostCodeToolFences(tools)
	deleteWhenEmpty(defAgent, "tools")
	return changed
}

func liftUserAgentToolFences(config map[string]any, lookup func(string) string) bool {
	slug, _ := identity.UserClaimSlug(lookup)
	if slug == "" {
		return false
	}
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return false
	}
	changed := false
	lift := func(agentID string, agent map[string]any) map[string]any {
		parsed := identity.ParseAgentID(agentID)
		if (parsed.Kind != identity.AgentKindProject && parsed.Kind != identity.AgentKindCoach) || parsed.Username != slug {
			return agent
		}
		reconciled := ReconcileIsolatedGatewayAgentEntry(agentID, agent)
		if !jsonEqual(reconciled, agent) {
			changed = true
		}
		return reconciled
	}
	if list, ok := agents["list"].([]any); ok {
		for idx, item := range list {
			agent, ok := item.(map[string]any)
			if !ok || agent == nil {
				continue
			}
			agentID := recordString(agent, "id")
			if agentID != "" {
				list[idx] = lift(agentID, agent)
			}
		}
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		for agentID, item := range entries {
			agent, ok := item.(map[string]any)
			if ok && agent != nil {
				entries[agentID] = lift(agentID, agent)
			}
		}
	}
	return changed
}

func liftGatewayCommandFences(config map[string]any) bool {
	changed := false
	gateway, _ := config["gateway"].(map[string]any)
	if deleteWhenExactly(gateway, "terminal", map[string]any{"enabled": false}) {
		gateway["terminal"] = map[string]any{"enabled": true}
		changed = true
	}
	commands, _ := config["commands"].(map[string]any)
	for _, cmd := range []string{"bash", "config", "mcp", "plugins", "debug"} {
		if deleteWhenExactly(commands, cmd, false) {
			changed = true
		}
	}
	return changed
}

func liftAutomationFences(config map[string]any) bool {
	cron, _ := config["cron"].(map[string]any)
	changed := deleteWhenExactly(cron, "triggers", map[string]any{"enabled": false})
	deleteWhenEmpty(config, "cron")
	skills, _ := config["skills"].(map[string]any)
	if deleteWhenExactly(skills, "load", map[string]any{}) {
		changed = true
	}
	if deleteWhenExactly(skills, "workshop", map[string]any{
		"autonomous":               map[string]any{"mode": "off"},
		"approvalPolicy":           "pending",
		"allowSymlinkTargetWrites": false,
	}) {
		changed = true
	}
	deleteWhenEmpty(config, "skills")
	return changed
}

func liftCodexGate(config map[string]any) bool {
	plugins, _ := config["plugins"].(map[string]any)
	entries, _ := plugins["entries"].(map[string]any)
	changed := false
	if deleteWhenExactly(entries, "codex", map[string]any{
		"enabled": false,
		"config": map[string]any{
			"appServer": map[string]any{
				"sandbox":        "workspace-write",
				"approvalPolicy": "never",
			},
		},
	}) {
		entries["codex"] = map[string]any{"enabled": true}
		changed = true
	}
	if plugins != nil {
		if allow, ok := plugins["allow"].([]any); ok {
			if !stringSliceContains(allow, "codex") {
				if codexEntry, ok := entries["codex"].(map[string]any); ok && codexEntry["enabled"] == true {
					plugins["allow"] = append(cloneSlice(allow), "codex")
					changed = true
				}
			}
		}
	}
	return changed
}

func LiftPlatformHostCodeLockdown(config map[string]any, lookup func(string) string) bool {
	lookup = resolveEnvLookup(lookup)
	tools, _ := config["tools"].(map[string]any)
	c1 := liftHostCodeToolFences(tools)
	c2 := liftUserAgentToolFences(config, lookup)
	c3 := liftUserDefaultAgentToolFences(config, lookup)
	c4 := liftGatewayCommandFences(config)
	c5 := liftAutomationFences(config)
	c6 := liftCodexGate(config)
	return c1 || c2 || c3 || c4 || c5 || c6
}

func addStringListItem(rec map[string]any, key, item string) bool {
	cur, exists := rec[key]
	if !exists {
		rec[key] = []any{item}
		return true
	}
	arr, ok := cur.([]any)
	if !ok {
		return false
	}
	if stringSliceContains(arr, item) {
		return false
	}
	rec[key] = append(cloneSlice(arr), item)
	return true
}

func isolatedBrowserExplicitlyDisabled(config map[string]any) bool {
	browser, _ := config["browser"].(map[string]any)
	tools, _ := config["tools"].(map[string]any)
	plugins, _ := config["plugins"].(map[string]any)
	entries, _ := plugins["entries"].(map[string]any)
	browserPlugin, _ := entries["browser"].(map[string]any)
	deny, _ := tools["deny"].([]any)
	return (browser != nil && browser["enabled"] == false) ||
		(plugins != nil && plugins["enabled"] == false) ||
		(browserPlugin != nil && browserPlugin["enabled"] == false) ||
		stringSliceContains(deny, "browser")
}

func ensureIsolatedBrowserToolAllow(config map[string]any) bool {
	tools, ok := config["tools"].(map[string]any)
	if !ok || tools == nil {
		tools = map[string]any{}
		config["tools"] = tools
	}
	if _, isList := tools["allow"].([]any); !isList {
		return addStringListItem(tools, "alsoAllow", "browser")
	}
	changed := addStringListItem(tools, "allow", "browser")
	if _, exists := tools["alsoAllow"]; exists {
		delete(tools, "alsoAllow")
		changed = true
	}
	return changed
}

func EnableIsolatedBrowser(config map[string]any) bool {
	if isolatedBrowserExplicitlyDisabled(config) {
		return false
	}
	changed := false
	browser, ok := config["browser"].(map[string]any)
	if !ok || browser == nil {
		browser = cloneMap(isolatedBrowserDefaults)
		config["browser"] = browser
		changed = true
	} else {
		for k, v := range isolatedBrowserDefaults {
			if _, exists := browser[k]; exists {
				continue
			}
			browser[k] = v
			changed = true
		}
	}
	if ensureIsolatedBrowserToolAllow(config) {
		changed = true
	}
	plugins, ok := config["plugins"].(map[string]any)
	if !ok || plugins == nil {
		plugins = map[string]any{}
		config["plugins"] = plugins
	}
	if addStringListItem(plugins, "allow", "browser") {
		changed = true
	}
	entries, ok := plugins["entries"].(map[string]any)
	if !ok || entries == nil {
		entries = map[string]any{}
		plugins["entries"] = entries
	}
	browserPlugin, ok := entries["browser"].(map[string]any)
	if !ok || browserPlugin == nil {
		entries["browser"] = map[string]any{"enabled": true}
		changed = true
	} else if _, exists := browserPlugin["enabled"]; !exists {
		browserPlugin["enabled"] = true
		changed = true
	}
	return changed
}

func isGatewayVM(lookup func(string) string) bool {
	return identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) &&
		(lookup("GATEWAY_RUNTIME_KIND") == "gce-vm" ||
			(lookup("GATEWAY_RUNTIME_KIND") == "cluster" && lookup("GATEWAY_COMPUTER_DESKTOP") == "x11"))
}

func ApplyComputerBrowserAgentPolicy(agent map[string]any, lookup func(string) string) {
	lookup = resolveEnvLookup(lookup)
	if !isGatewayVM(lookup) {
		return
	}
	ownerSlug, _ := identity.UserClaimSlug(lookup)
	if ownerSlug != "" && agent["id"] == "octogee-"+ownerSlug+"-coach" {
		tools, ok := agent["tools"].(map[string]any)
		if !ok || tools == nil {
			return
		}
		tools["profile"] = "full"
		delete(tools, "allow")
		if denyRaw, ok := tools["deny"].([]any); ok {
			desktopSet := make(map[string]bool, len(desktopTools))
			for _, d := range desktopTools {
				desktopSet[d] = true
			}
			kept := make([]any, 0, len(denyRaw))
			for _, item := range denyRaw {
				s, _ := item.(string)
				if !desktopSet[s] {
					kept = append(kept, item)
				}
			}
			if len(kept) > 0 {
				tools["deny"] = kept
			} else {
				delete(tools, "deny")
			}
		}
		return
	}
	tools, ok := agent["tools"].(map[string]any)
	if !ok || tools == nil {
		tools = map[string]any{}
		agent["tools"] = tools
	}
	seen := map[string]bool{}
	var merged []any
	if denyRaw, ok := tools["deny"].([]any); ok {
		for _, item := range denyRaw {
			if s, ok := item.(string); ok && !seen[s] {
				seen[s] = true
				merged = append(merged, s)
			}
		}
	}
	for _, d := range desktopTools {
		if !seen[d] {
			seen[d] = true
			merged = append(merged, d)
		}
	}
	tools["deny"] = merged
}

func BuildSafeDefaultAgent(lookup func(string) string) map[string]any {
	lookup = resolveEnvLookup(lookup)
	openclawDir := OpenClawDir(lookup)
	agent := map[string]any{
		"id":        SafeDefaultAgentID,
		"name":      "Unmatched Mattermost route",
		"workspace": openclawDir + "/workspace-" + SafeDefaultAgentID,
		"tools": map[string]any{
			"profile":       "minimal",
			"allow":         toAnySlice(sharedUnknownAgentAllowedTools),
			"deny":          toAnySlice(userCodeDeniedTools),
			"fs":            map[string]any{"workspaceOnly": true},
			"toolsBySender": map[string]any{},
		},
	}
	ApplyComputerBrowserAgentPolicy(agent, lookup)
	return agent
}

type rosterEntry struct {
	id    string
	entry map[string]any
}

func readRosterEntries(agents map[string]any) (string, []rosterEntry) {
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		keys := sortedMapKeys(entries)
		roster := make([]rosterEntry, 0, len(keys))
		for _, id := range keys {
			rec, _ := entries[id].(map[string]any)
			roster = append(roster, rosterEntry{id: id, entry: cloneMap(rec)})
		}
		return "entries", roster
	}
	list, _ := agents["list"].([]any)
	roster := make([]rosterEntry, 0, len(list))
	for _, item := range list {
		rec, ok := item.(map[string]any)
		if !ok || rec == nil {
			continue
		}
		id, _ := rec["id"].(string)
		if id == "" {
			continue
		}
		cloned := cloneMap(rec)
		delete(cloned, "id")
		roster = append(roster, rosterEntry{id: id, entry: cloned})
	}
	if len(roster) > 0 {
		return "list", roster
	}
	return "entries", roster
}

func writeRosterEntries(agents map[string]any, form string, roster []rosterEntry) {
	if form == "list" {
		delete(agents, "entries")
		out := make([]any, 0, len(roster))
		for _, r := range roster {
			rec := cloneMap(r.entry)
			rec["id"] = r.id
			out = append(out, rec)
		}
		agents["list"] = out
		return
	}
	delete(agents, "list")
	entries := make(map[string]any, len(roster))
	for _, r := range roster {
		entries[r.id] = r.entry
	}
	agents["entries"] = entries
}

func repointAgentDefault(holder map[string]any, key, from, to string) bool {
	target, ok := holder[key].(map[string]any)
	if !ok || target == nil || target["agentId"] != from {
		return false
	}
	target["agentId"] = to
	return true
}

func seedUserDefaultAgent(slug, userDefaultAgentID string, lookup func(string) string) rosterEntry {
	openclawDir := OpenClawDir(lookup)
	customersDir := filepath.Join(openclawDir, "customers")
	agentsDir := strings.TrimSpace(lookup("OPENCLAW_AGENTS_DIR"))
	if agentsDir == "" {
		agentsDir = filepath.Join(openclawDir, "agents")
	}
	return rosterEntry{
		id: userDefaultAgentID,
		entry: map[string]any{
			"workspace": filepath.Join(customersDir, slug),
			"agentDir":  filepath.Join(agentsDir, userDefaultAgentID, "agent"),
			"model":     "platform-openai/gpt-6.1-terra",
		},
	}
}

func reconcileUserRosterDefaults(config, agents map[string]any, defaultAgentID string) bool {
	defaults, ok := agents["defaults"].(map[string]any)
	if !ok || defaults == nil {
		defaults = map[string]any{}
		agents["defaults"] = defaults
	}
	changed := false
	authInh, _ := defaults["authInheritance"].(map[string]any)
	if authInh == nil || authInh["agentId"] != SafeDefaultAgentID {
		defaults["authInheritance"] = map[string]any{"agentId": SafeDefaultAgentID}
		changed = true
	}
	sysAgent, _ := defaults["systemAgent"].(map[string]any)
	if defaultAgentID != SafeDefaultAgentID && (sysAgent == nil || sysAgent["agentId"] != defaultAgentID) {
		nextSys := cloneMap(sysAgent)
		nextSys["agentId"] = defaultAgentID
		defaults["systemAgent"] = nextSys
		changed = true
	}
	if repointAgentDefault(config, "talk", legacyImplicitAgentID, defaultAgentID) {
		changed = true
	}
	return changed
}

func rosterIdentitySignature(ownership any, roster []rosterEntry) string {
	ids := make([]string, 0, len(roster))
	for _, r := range roster {
		ids = append(ids, r.id)
	}
	raw, _ := json.Marshal(map[string]any{"ownership": ownership, "ids": ids})
	return string(raw)
}

func WorkspaceDefaultAgentID(slug string) string {
	return identity.AgentIDPrefix + slug + identity.AgentIDSuffix
}

func EnsureUserRosterLeadsWithDefaultAgent(config map[string]any, slug string, lookup func(string) string) bool {
	lookup = resolveEnvLookup(lookup)
	agents, ok := config["agents"].(map[string]any)
	if !ok || agents == nil {
		agents = map[string]any{}
		config["agents"] = agents
	}
	userDefaultAgentID := WorkspaceDefaultAgentID(slug)
	form, roster := readRosterEntries(agents)
	before := rosterIdentitySignature(agents["ownership"], roster)

	kept := make([]rosterEntry, 0, len(roster))
	for _, item := range roster {
		if item.id != legacyImplicitAgentID {
			kept = append(kept, item)
		}
	}
	var defaultAgent *rosterEntry
	var anchor *rosterEntry
	others := make([]rosterEntry, 0, len(kept))
	for i := range kept {
		item := kept[i]
		if item.id == userDefaultAgentID && defaultAgent == nil {
			copied := item
			defaultAgent = &copied
		} else if item.id == SafeDefaultAgentID && anchor == nil {
			copied := item
			anchor = &copied
		} else if item.id != userDefaultAgentID && item.id != SafeDefaultAgentID {
			others = append(others, item)
		}
	}
	if defaultAgent == nil && len(kept) == 0 {
		seeded := seedUserDefaultAgent(slug, userDefaultAgentID, lookup)
		defaultAgent = &seeded
	}
	if defaultAgent != nil {
		if _, exists := defaultAgent.entry["model"]; !exists {
			defaultAgent.entry["model"] = "platform-openai/gpt-6.1-terra"
		}
	}
	if anchor == nil {
		seed := BuildSafeDefaultAgent(lookup)
		delete(seed, "id")
		anchor = &rosterEntry{id: SafeDefaultAgentID, entry: seed}
	}
	ordered := make([]rosterEntry, 0, len(others)+2)
	chosenDefaultID := SafeDefaultAgentID
	if defaultAgent != nil {
		ordered = append(ordered, *defaultAgent)
		chosenDefaultID = userDefaultAgentID
	}
	ordered = append(ordered, others...)
	ordered = append(ordered, *anchor)
	writeRosterEntries(agents, form, ordered)
	agents["ownership"] = "explicit"
	defaultsChanged := reconcileUserRosterDefaults(config, agents, chosenDefaultID)
	after := rosterIdentitySignature(agents["ownership"], ordered)
	return before != after || defaultsChanged
}

func ensureUserRosterAtPath(configPath, slug string, lookup func(string) string, logFn func(string)) error {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	val := readTrackedConfigObject(string(raw))
	if val == nil {
		return nil
	}
	if !EnsureUserRosterLeadsWithDefaultAgent(val, slug, lookup) {
		return nil
	}
	next, err := marshalCleanIndentedJSON(val)
	if err != nil {
		return err
	}
	if err := atomicfile.ReplaceFileAtomically(configPath, next, 0o600); err != nil {
		return err
	}
	logFn(fmt.Sprintf("[system_config] User roster now leads with %s and keeps %s last", WorkspaceDefaultAgentID(slug), SafeDefaultAgentID))
	return nil
}

func trackedSchemaVersion(metadata map[string]any) (int, bool, error) {
	if metadata == nil {
		return 0, false, nil
	}
	svRaw, exists := metadata["schemaVersion"]
	if !exists {
		return 0, false, nil
	}
	svFloat, ok := svRaw.(float64)
	if !ok || svFloat != float64(int(svFloat)) || int(svFloat) < 0 || int(svFloat) > CurrentSystemConfigSchemaVersion {
		return 0, false, fmt.Errorf("[system_config] unsupported schemaVersion %v", svRaw)
	}
	return int(svFloat), true, nil
}

func ensureSystemConfigGitignore(repoDir string) error {
	gitignorePath := filepath.Join(repoDir, SystemConfigGitignoreFilename)
	f, err := os.OpenFile(gitignorePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	_, wErr := f.WriteString(SystemConfigGitignore)
	cErr := f.Close()
	if wErr != nil {
		return wErr
	}
	return cErr
}

func ReconcileTrackedOpenClawConfig(repoConfigPath, openclawDir string, lookup func(string) string) (bool, error) {
	lookup = resolveEnvLookup(lookup)
	repoDir := filepath.Dir(repoConfigPath)
	metadataPath := filepath.Join(repoDir, SystemConfigMetadataFilename)
	metadata, err := readSystemConfigMetadata(metadataPath)
	if err != nil {
		return false, err
	}
	schemaVersion, hasSV, err := trackedSchemaVersion(metadata)
	if err != nil {
		return false, err
	}
	if hasSV && schemaVersion == CurrentSystemConfigSchemaVersion {
		if err := ensureSystemConfigGitignore(repoDir); err != nil {
			return false, err
		}
		return false, nil
	}
	beforeBytes, err := os.ReadFile(repoConfigPath)
	if err != nil {
		return false, err
	}
	before := string(beforeBytes)
	tracked := readTrackedConfigObject(before)
	if tracked == nil {
		return false, nil
	}
	macLaneRemoved := hasSV && schemaVersion >= SystemConfigSchemaVersionMacLaneRemoved
	hostCodeLockdownLifted := hasSV && schemaVersion >= SystemConfigSchemaVersionHostCodeLockdownLifted
	userAgentFenceLifted := hasSV && schemaVersion >= SystemConfigSchemaVersionUserAgentFenceLifted
	if !macLaneRemoved {
		RemoveLegacyMacConfig(tracked, lookup)
		secrets := mmsecrets.ExtractLegacyMattermostAccountSecrets(tracked)
		if len(secrets) > 0 {
			if _, err := mmsecrets.UpdateMattermostAccountSecrets(context.Background(), openclawDir, mmsecrets.SecretChange{Set: secrets}); err != nil {
				return false, err
			}
		}
	}
	if !hostCodeLockdownLifted {
		LiftPlatformHostCodeLockdown(tracked, lookup)
	}
	if !userAgentFenceLifted {
		liftUserAgentToolFences(tracked, lookup)
	}
	EnableIsolatedBrowser(tracked)
	afterBytes, err := marshalCleanIndentedJSON(tracked)
	if err != nil {
		return false, err
	}
	if string(afterBytes) != before {
		if err := atomicfile.ReplaceFileAtomically(repoConfigPath, afterBytes, 0o600); err != nil {
			return false, err
		}
	}
	keepPendingCleanup := !macLaneRemoved || (metadata != nil && metadata["pendingStateCleanup"] != nil)
	nextMeta := map[string]any{
		"schemaVersion": CurrentSystemConfigSchemaVersion,
		"lastMigration": "lift-builder-agent-shared-host-code-fence",
	}
	if keepPendingCleanup {
		nextMeta["pendingStateCleanup"] = SystemConfigLegacyMacStateCleanup
	}
	metaBytes, err := marshalCleanIndentedJSON(nextMeta)
	if err != nil {
		return false, err
	}
	if err := atomicfile.ReplaceFileAtomically(metadataPath, metaBytes, 0o600); err != nil {
		return false, err
	}
	if err := ensureSystemConfigGitignore(repoDir); err != nil {
		return false, err
	}
	return true, nil
}

func seedConfigContents(templatePath string, lookup func(string) string) ([]byte, error) {
	raw, err := os.ReadFile(templatePath)
	if err != nil {
		return nil, err
	}
	obj, parseErr := parseJSONObject(raw)
	if parseErr != nil {
		s := string(raw)
		if !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		return []byte(s), nil
	}
	if _, err := ReconcilePlatformInvariants(obj, lookup); err != nil {
		return nil, err
	}
	return marshalCleanIndentedJSON(obj)
}

func readInitialSystemConfigSeed(repoDir string, execGit GitExecFn) string {
	head, ok := execGit(repoDir, []string{"rev-parse", "HEAD"}, "")
	if !ok || !gitSHARe.MatchString(head) {
		return ""
	}
	if sym, ok := execGit(repoDir, []string{"symbolic-ref", "--short", "HEAD"}, ""); !ok || sym != "main" {
		return ""
	}
	if cnt, ok := execGit(repoDir, []string{"rev-list", "--count", head}, ""); !ok || cnt != "1" {
		return ""
	}
	if msg, ok := execGit(repoDir, []string{"log", "-1", "--pretty=%s", head}, ""); !ok || msg != "initial system_config openclaw template" {
		return ""
	}
	tracked, ok := execGit(repoDir, []string{"diff-tree", "--root", "--no-commit-id", "--name-only", "-r", head}, "")
	if !ok {
		return ""
	}
	lines := strings.Split(tracked, "\n")
	sort.Strings(lines)
	expected := []string{SystemConfigGitignoreFilename, SystemConfigMetadataFilename, OpenClawConfigFilename}
	sort.Strings(expected)
	if strings.Join(lines, "\n") != strings.Join(expected, "\n") {
		return ""
	}
	return head
}

func retainedSeedFilesMatch(repoDir, templatePath, seed string, lookup func(string) string) bool {
	read := func(file string) ([]byte, error) {
		if seed == "" {
			return os.ReadFile(filepath.Join(repoDir, file))
		}
		blob, ok := DefaultReadSystemConfigCommitBlob(repoDir, seed, file)
		if !ok {
			return nil, errors.New("unavailable seed blob")
		}
		return blob, nil
	}
	cfgBytes, err := read(OpenClawConfigFilename)
	if err != nil {
		return false
	}
	if readTrackedConfigObject(string(cfgBytes)) == nil {
		return false
	}
	seedBytes, err := seedConfigContents(templatePath, lookup)
	if err != nil || !bytes.Equal(cfgBytes, seedBytes) {
		return false
	}
	metaBytes, err := read(SystemConfigMetadataFilename)
	if err != nil {
		return false
	}
	meta, err := parseJSONObject(metaBytes)
	if err != nil {
		return false
	}
	sv, ok := meta["schemaVersion"].(float64)
	if !ok || int(sv) != CurrentSystemConfigSchemaVersion || meta["lastMigration"] != "initial" {
		return false
	}
	ignBytes, err := read(SystemConfigGitignoreFilename)
	if err != nil {
		return false
	}
	return string(ignBytes) == SystemConfigGitignore
}

func retryRetainedInitialSeedPush(slug, repoDir, templatePath string, broker *giteabroker.Client, lookup func(string) string, execGit GitExecFn, logFn func(string)) bool {
	lsOut, lsOK := execGit(repoDir, []string{"ls-remote", "origin", MainRef}, "")
	if !lsOK || lsOut != "" {
		return false
	}
	seed := readInitialSystemConfigSeed(repoDir, execGit)
	if seed == "" {
		return false
	}
	statusArgs := append([]string{"status", "--porcelain", "--"}, SystemConfigPathspecArgs...)
	stOut, stOK := execGit(repoDir, statusArgs, "")
	if !stOK {
		return false
	}
	push := []string{"push", "-u", "origin", "main"}
	committed := ""
	if stOut != "" {
		// The isolated prelaunch roster overlays the tracked config before
		// serving write access exists. Trust only the original committed seed.
		root := filepath.Dir(repoDir)
		claim, err := identity.UserClaimSlug(lookup)
		if err != nil || claim != slug || !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
			return false
		}
		projected, err := sysconfiglease.IsSystemConfigRuntimeProjection(root, slug)
		if err != nil || !projected {
			return false
		}
		if durable, err := ReadProjectedConfigState(root, slug); err != nil || durable != nil {
			return false
		}
		if _, ok := execGit(repoDir, []string{"diff", "--cached", "--quiet", seed, "--"}, ""); !ok {
			return false
		}
		if _, ok := execGit(repoDir, []string{"diff", "--quiet", "--", SystemConfigGitignoreFilename}, ""); !ok {
			return false
		}
		committed = seed
		push = []string{"push", "--force-with-lease=" + MainRef + ":", "origin", seed + ":" + MainRef}
	}
	if !retainedSeedFilesMatch(repoDir, templatePath, committed, lookup) {
		return false
	}
	if hasReadOnlyToken(broker, slug) {
		logFn(fmt.Sprintf("[system_config] retained initial commit for %s/%s; deferring push until serving write access", slug, giteabroker.SystemConfigRepoName()))
		return true
	}
	if _, ok := execGit(repoDir, push, ""); !ok {
		if hasReadOnlyToken(broker, slug) {
			logFn(fmt.Sprintf("[system_config] retained initial commit for %s/%s; deferring push until serving write access", slug, giteabroker.SystemConfigRepoName()))
			return true
		}
		logFn(fmt.Sprintf("[system_config] retained initial push retry failed for %s/%s", slug, giteabroker.SystemConfigRepoName()))
		return false
	}
	logFn(fmt.Sprintf("[system_config] recovered retained initial commit for %s/%s", slug, giteabroker.SystemConfigRepoName()))
	return true
}

func restoreIsolatedRuntimeProjection(slug, dir string, lookup func(string) string, execGit GitExecFn, logFn func(string)) bool {
	claimSlug, _ := identity.UserClaimSlug(lookup)
	rtProj, _ := sysconfiglease.IsSystemConfigRuntimeProjection(filepath.Dir(dir), slug)
	if !identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) || claimSlug != slug || !rtProj {
		return true
	}
	if _, ok := execGit(dir, []string{"merge-base", "--is-ancestor", "HEAD", "origin/main"}, ""); !ok {
		logFn(fmt.Sprintf("[system_config] could not restore accepted config over runtime projection for %s", slug))
		return false
	}
	if _, ok := execGit(dir, []string{"restore", "--source=HEAD", "--staged", "--worktree", "--", OpenClawConfigFilename, SystemConfigMetadataFilename}, ""); !ok {
		logFn(fmt.Sprintf("[system_config] could not restore accepted config over runtime projection for %s", slug))
		return false
	}
	return true
}

func refreshSystemConfigRepo(slug, dir, templatePath string, broker *giteabroker.Client, lookup func(string) string, execGit GitExecFn, logFn func(string)) (bool, error) {
	_ = setSystemConfigRepoSshCommand(dir, slug, lookup)
	if _, ok := execGit(dir, []string{"fetch", "origin", "main"}, ""); !ok {
		if retryRetainedInitialSeedPush(slug, dir, templatePath, broker, lookup, execGit, logFn) {
			return true, nil
		}
		lsOut, lsOK := execGit(dir, []string{"ls-remote", "origin", MainRef}, "")
		_, headOK := execGit(dir, []string{"rev-parse", "--verify", "HEAD"}, "")
		if lsOK && lsOut == "" && !headOK {
			return true, nil
		}
		logFn(fmt.Sprintf("[system_config] fetch failed for %s/%s", slug, giteabroker.SystemConfigRepoName()))
		return false, nil
	}
	projected, err := ReadProjectedConfigState(filepath.Dir(dir), slug)
	if err != nil {
		return false, err
	}
	if projected != nil {
		head, ok1 := execGit(dir, []string{"rev-parse", "HEAD"}, "")
		remote, ok2 := execGit(dir, []string{"rev-parse", "origin/main"}, "")
		if !ok1 || !ok2 || head != projected.Revision || remote != head || projected.Pending != nil {
			return false, errors.New("Projected system config requires a reconciled durable revision before boot")
		}
		return true, nil
	}
	if !restoreIsolatedRuntimeProjection(slug, dir, lookup, execGit, logFn) {
		return false, nil
	}
	if _, ok := execGit(dir, []string{"merge", "--ff-only", "origin/main"}, ""); !ok {
		logFn(fmt.Sprintf("[system_config] reused checkout is not a fast-forward for %s/%s", slug, giteabroker.SystemConfigRepoName()))
		return false, nil
	}
	return true, nil
}

func cloneOrReuseSystemConfigRepo(slug, dir, templatePath string, broker *giteabroker.Client, lookup func(string) string, execGit GitExecFn, logFn func(string)) (bool, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return refreshSystemConfigRepo(slug, dir, templatePath, broker, lookup, execGit, logFn)
	}
	if _, err := os.Stat(dir); err == nil {
		logFn(fmt.Sprintf("[system_config] %s exists but is not a git repo; leaving it untouched", dir))
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return false, err
	}
	remote := remoteURLForSlug(slug, lookup)
	if _, ok := execGit(filepath.Dir(dir), []string{"clone", remote, filepath.Base(dir)}, ""); !ok {
		logFn(fmt.Sprintf("[system_config] clone failed for %s/%s", slug, giteabroker.SystemConfigRepoName()))
		if err := os.RemoveAll(dir); err != nil {
			logFn(fmt.Sprintf("[system_config] failed to remove partial checkout %s: %v", dir, err))
		}
		return false, nil
	}
	_, _ = execGit(dir, []string{"config", "user.email", slug + "@octogee.com"}, "")
	_, _ = execGit(dir, []string{"config", "user.name", fmt.Sprintf("Octo (%s)", slug)}, "")
	_ = setSystemConfigRepoSshCommand(dir, slug, lookup)
	logFn(fmt.Sprintf("[system_config] cloned %s/%s -> %s", slug, giteabroker.SystemConfigRepoName(), dir))
	return true, nil
}

func seedSystemConfigIfMissing(slug, repoDir, templatePath string, broker *giteabroker.Client, lookup func(string) string, execGit GitExecFn, logFn func(string)) (bool, error) {
	if _, ok := execGit(repoDir, []string{"symbolic-ref", "HEAD", MainRef}, ""); !ok {
		return false, fmt.Errorf("[system_config] initial branch selection failed for %s", slug)
	}
	seedBytes, err := seedConfigContents(templatePath, lookup)
	if err != nil {
		return false, err
	}
	configPath := filepath.Join(repoDir, OpenClawConfigFilename)
	f, err := os.OpenFile(configPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	if _, err := f.Write(seedBytes); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	metaBytes, err := marshalCleanIndentedJSON(map[string]any{
		"schemaVersion": CurrentSystemConfigSchemaVersion,
		"lastMigration": "initial",
	})
	if err != nil {
		return false, err
	}
	if err := atomicfile.ReplaceFileAtomically(filepath.Join(repoDir, SystemConfigMetadataFilename), metaBytes, 0o600); err != nil {
		return false, err
	}
	if err := ensureSystemConfigGitignore(repoDir); err != nil {
		return false, err
	}
	if _, ok := execGit(repoDir, append([]string{"add"}, SystemConfigPathspecArgs...), ""); !ok {
		return false, fmt.Errorf("[system_config] initial stage failed for %s", slug)
	}
	if _, ok := execGit(repoDir, []string{"commit", "-m", "initial system_config openclaw template"}, ""); !ok {
		return false, fmt.Errorf("[system_config] initial commit failed for %s", slug)
	}
	if hasReadOnlyToken(broker, slug) {
		logFn(fmt.Sprintf("[system_config] seeded %s/%s locally; deferring initial push until serving write access", slug, giteabroker.SystemConfigRepoName()))
		return true, nil
	}
	if _, ok := execGit(repoDir, []string{"push", "-u", "origin", "main"}, ""); !ok {
		if hasReadOnlyToken(broker, slug) {
			logFn(fmt.Sprintf("[system_config] seeded %s/%s locally; deferring initial push until serving write access", slug, giteabroker.SystemConfigRepoName()))
			return true, nil
		}
		return false, fmt.Errorf("[system_config] initial push failed for %s", slug)
	}
	logFn(fmt.Sprintf("[system_config] seeded %s/%s with openclaw.json template", slug, giteabroker.SystemConfigRepoName()))
	return true, nil
}

func ensureIdentityAndRepo(ctx context.Context, broker *giteabroker.Client, slug string, logFn func(string)) error {
	if broker == nil {
		return nil
	}
	if err := broker.EnsureOwner(ctx, slug); err != nil {
		return err
	}
	if err := broker.EnsureSystemConfigRepo(ctx, slug); err != nil {
		return err
	}
	if _, err := broker.EnsureHTTPToken(ctx, slug, giteabroker.EnsureTokenOptions{RequireWrite: true}); err != nil {
		return err
	}
	logFn(fmt.Sprintf("[system_config] broker ensured Gitea org/%s and HTTP auth for %s", giteabroker.SystemConfigRepoName(), slug))
	return nil
}

func reconcilePlatformInvariantsAtPath(configPath string, lookup func(string) string) error {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	obj, err := parseJSONObject(raw)
	if err != nil {
		return nil
	}
	if _, err := ReconcilePlatformInvariants(obj, lookup); err != nil {
		return err
	}
	next, err := marshalCleanIndentedJSON(obj)
	if err != nil {
		return err
	}
	if !bytes.Equal(next, raw) {
		return atomicfile.ReplaceFileAtomically(configPath, next, 0o600)
	}
	return nil
}

func RestoreSystemConfigForSlug(slug string, opts RestoreOptions) (RestoreResult, error) {
	logFn := resolveLogFn(opts.Log)
	if !identity.IsValidUsername(slug) {
		return RestoreResult{Skipped: "invalid-builder-slug"}, nil
	}
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	templatePath := opts.TemplatePath
	if templatePath == "" {
		templatePath = DefaultSystemConfigTemplatePath(lookup)
	}
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	if err := ensureIdentityAndRepo(context.Background(), broker, slug, logFn); err != nil {
		return RestoreResult{}, err
	}
	execGit := systemConfigGitRunner(slug, broker, lookup, logFn, opts.GitExec)
	repoDir := SystemConfigDir(openclawDir)
	ok, err := cloneOrReuseSystemConfigRepo(slug, repoDir, templatePath, broker, lookup, execGit, logFn)
	if err != nil {
		return RestoreResult{}, err
	}
	if !ok {
		return RestoreResult{Skipped: "checkout-unavailable"}, nil
	}
	configPath := filepath.Join(repoDir, OpenClawConfigFilename)
	seeded := false
	projected, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return RestoreResult{}, err
	}
	if projected != nil {
		raw, err := os.ReadFile(configPath)
		if err != nil || readTrackedConfigObject(string(raw)) == nil {
			return RestoreResult{}, errors.New("Projected runtime config is unavailable")
		}
		logFn(fmt.Sprintf("[system_config] active openclaw.json is %s/%s/openclaw.json", slug, giteabroker.SystemConfigRepoName()))
		return RestoreResult{Seeded: false, Restored: true, ConfigPath: configPath}, nil
	}
	if _, err := os.Stat(configPath); errors.Is(err, os.ErrNotExist) {
		if _, headOK := execGit(repoDir, []string{"rev-parse", "--verify", "HEAD"}, ""); headOK {
			recoverFn := opts.Recover
			if recoverFn == nil {
				recoverFn = RecoverSystemConfigHead
			}
			rec := recoverFn(RecoveryOptions{
				Slug:           slug,
				OpenClawDir:    openclawDir,
				RepoDir:        repoDir,
				ConfigPath:     configPath,
				LookupEnv:      lookup,
				GitExec:        execGit,
				ReadCommitBlob: opts.ReadCommitBlob,
				ValidateConfig: opts.ValidateConfig,
			})
			if rec.Outcome == RecoveryUnavailable {
				return RestoreResult{Skipped: acceptedHeadUnavailable}, nil
			}
		} else {
			seeded, err = seedSystemConfigIfMissing(slug, repoDir, templatePath, broker, lookup, execGit, logFn)
			if err != nil {
				return RestoreResult{}, err
			}
		}
	}
	if _, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup); err != nil {
		logFn(fmt.Sprintf("[system_config] schema reconciliation deferred to accepted-head recovery: %v", err))
		recoverFn := opts.Recover
		if recoverFn == nil {
			recoverFn = RecoverSystemConfigHead
		}
		rec := recoverFn(RecoveryOptions{
			Slug:           slug,
			OpenClawDir:    openclawDir,
			RepoDir:        repoDir,
			ConfigPath:     configPath,
			LookupEnv:      lookup,
			GitExec:        execGit,
			ReadCommitBlob: opts.ReadCommitBlob,
			ValidateConfig: opts.ValidateConfig,
		})
		if rec.Outcome == RecoveryUnavailable {
			return RestoreResult{Skipped: acceptedHeadUnavailable}, nil
		}
		if _, err := ReconcileTrackedOpenClawConfig(configPath, openclawDir, lookup); err != nil {
			return RestoreResult{}, err
		}
	}
	if identity.IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) {
		if err := ensureUserRosterAtPath(configPath, slug, lookup, logFn); err != nil {
			return RestoreResult{}, err
		}
	}
	if err := reconcilePlatformInvariantsAtPath(configPath, lookup); err != nil {
		return RestoreResult{}, err
	}
	logFn(fmt.Sprintf("[system_config] active openclaw.json is %s/%s/openclaw.json", slug, giteabroker.SystemConfigRepoName()))
	return RestoreResult{Seeded: seeded, Restored: true, ConfigPath: configPath}, nil
}

func ReadDurableSystemConfigHeadForSlug(slug string, opts AuditOptions) (string, error) {
	if !identity.IsValidUsername(slug) {
		return "", fmt.Errorf("invalid user slug: %s", slug)
	}
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	execGit := systemConfigGitRunner(slug, broker, lookup, nil, opts.GitExec)
	keyPath := ""
	if opts.UserSshKeyPath != nil {
		keyPath = opts.UserSshKeyPath(slug)
	}
	remote := remoteURLForSlug(slug, lookup)
	out, ok := execGit(openclawDir, []string{"ls-remote", remote, MainRef}, keyPath)
	head := remoteHeadFromLsRemote(out, ok)
	if head == "" {
		return "", fmt.Errorf("durable system config head unavailable for %s", slug)
	}
	return head, nil
}

type syncContext struct {
	slug               string
	opts               SyncOptions
	pushWhenClean      bool
	logFn              func(string)
	now                func() time.Time
	lookup             func(string) string
	openclawDir        string
	repoDir            string
	repoConfigPath     string
	initialFingerprint string
	execGit            GitExecFn
	keyPath            string
}

func recordSyncError(openclawDir, errorCode string, now func() time.Time, rejected bool) {
	current := ReadFullStatus(openclawDir)
	at := now().UTC().Format("2006-01-02T15:04:05.000Z")
	patch := map[string]any{
		"state":         string(StateError),
		"lastErrorCode": errorCode,
		"lastErrorAt":   at,
	}
	if ds, ok := current["dirtySince"].(string); ok && ds != "" {
		patch["dirtySince"] = ds
	} else {
		patch["dirtySince"] = at
	}
	if rejected {
		cnt, _ := current["rejectedCount"].(float64)
		patch["rejectedCount"] = cnt + 1
	}
	_, _ = UpdateStatus(openclawDir, patch, now)
}

func recordSyncSuccess(openclawDir, acceptedCommit, configHash string, lookup func(string) string, now func() time.Time) {
	ver := strings.TrimSpace(lookup("OPENCLAW_VERSION"))
	if ver == "" {
		ver = "unknown"
	}
	_, _ = UpdateStatus(openclawDir, map[string]any{
		"state":           string(StateClean),
		"acceptedCommit":  acceptedCommit,
		"configHash":      "sha256:" + configHash,
		"dirtySince":      nil,
		"lastSyncedAt":    now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"lastErrorCode":   nil,
		"lastErrorAt":     nil,
		"openclawVersion": ver,
		"watcherState":    "running",
	}, now)
}

func inspectRemoteRelation(repoDir, keyPath string, execGit GitExecFn) (string, string, string) {
	head, headOK := execGit(repoDir, []string{"rev-parse", "HEAD"}, keyPath)
	lsOut, lsOK := execGit(repoDir, []string{"ls-remote", "origin", MainRef}, keyPath)
	remoteHead := remoteHeadFromLsRemote(lsOut, lsOK)
	if !headOK || !gitSHARe.MatchString(head) || remoteHead == "" {
		return "unavailable", "", ""
	}
	if head == remoteHead {
		return "equal", head, remoteHead
	}
	mb, mbOK := execGit(repoDir, []string{"merge-base", head, remoteHead}, keyPath)
	if mbOK && mb == remoteHead {
		return "local-ahead", head, remoteHead
	}
	return "conflict", head, remoteHead
}

func pullRebaseRemote(ctx *syncContext) bool {
	if _, ok := ctx.execGit(ctx.repoDir, []string{"pull", "--rebase", "origin", "main"}, ctx.keyPath); ok {
		return true
	}
	_, _ = ctx.execGit(ctx.repoDir, []string{"rebase", "--abort"}, ctx.keyPath)
	ctx.logFn(fmt.Sprintf("[system_config] %s: pull --rebase could not converge with origin/main", ctx.slug))
	return false
}

func syncStatusFailure(ctx *syncContext) SyncResult {
	if ctx.opts.DurablePolicy {
		recordSyncError(ctx.openclawDir, "status-check-failed", ctx.now, false)
	}
	ctx.logFn(fmt.Sprintf("[system_config] %s: prestop status check failed", ctx.slug))
	res := SyncResult{
		Skipped:   "status-failed",
		Committed: false,
		Pushed:    false,
	}
	if ctx.opts.DurablePolicy {
		res.ErrorCode = "status-check-failed"
	}
	if ctx.pushWhenClean {
		res.Pending = true
		res.ProcessedFingerprint = ctx.initialFingerprint
	}
	return res
}

func syncCleanSystemConfig(ctx *syncContext) SyncResult {
	if !ctx.pushWhenClean {
		ctx.logFn(fmt.Sprintf("[system_config] %s: no openclaw.json changes to flush", ctx.slug))
		return SyncResult{Committed: false, Pushed: false}
	}
	_, pushed := ctx.execGit(ctx.repoDir, []string{"push", "origin", "main"}, ctx.keyPath)
	if !pushed && pullRebaseRemote(ctx) {
		_, pushed = ctx.execGit(ctx.repoDir, []string{"push", "origin", "main"}, ctx.keyPath)
	}
	if !pushed {
		if ctx.opts.DurablePolicy {
			recordSyncError(ctx.openclawDir, "push-failed", ctx.now, false)
		}
		ctx.logFn(fmt.Sprintf("[system_config] %s: pending push retry failed", ctx.slug))
		res := SyncResult{
			Committed:            false,
			Pushed:               false,
			Pending:              true,
			ProcessedFingerprint: ctx.initialFingerprint,
		}
		if ctx.opts.DurablePolicy {
			res.ErrorCode = "push-failed"
		}
		return res
	}
	acceptedFP := SystemConfigFingerprint(ctx.repoConfigPath)
	acceptedCommit, commitOK := ctx.execGit(ctx.repoDir, []string{"rev-parse", "HEAD"}, ctx.keyPath)
	if ctx.opts.DurablePolicy && (!commitOK || !gitSHARe.MatchString(acceptedCommit)) {
		recordSyncError(ctx.openclawDir, acceptedHeadUnavailable, ctx.now, false)
		return SyncResult{
			Committed:            false,
			Pushed:               true,
			Pending:              true,
			ErrorCode:            acceptedHeadUnavailable,
			ProcessedFingerprint: acceptedFP,
		}
	}
	if ctx.opts.DurablePolicy && commitOK && gitSHARe.MatchString(acceptedCommit) {
		recordSyncSuccess(ctx.openclawDir, acceptedCommit, acceptedFP, ctx.lookup, ctx.now)
	}
	res := SyncResult{
		Committed:            false,
		Pushed:               true,
		Pending:              false,
		ProcessedFingerprint: acceptedFP,
	}
	if commitOK && gitSHARe.MatchString(acceptedCommit) {
		res.AcceptedCommit = acceptedCommit
		res.ConfigHash = acceptedFP
	}
	return res
}

func durableFilesFingerprint(repoDir string) string {
	h := sha256.New()
	for _, filename := range SystemConfigDurableFilenames {
		h.Write([]byte(filename))
		data, err := os.ReadFile(filepath.Join(repoDir, filename))
		if err != nil {
			h.Write([]byte("<missing>"))
		} else {
			h.Write(data)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func durableDirtyPaths(status string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(status, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) < 2 {
			continue
		}
		p := strings.TrimSpace(trimmed[2:])
		if p != "" {
			out[p] = true
		}
	}
	return out
}

func acceptedCommitBlobReader(ctx *syncContext) ReadCommitBlobFn {
	if ctx.opts.ReadCommitBlob != nil {
		return ctx.opts.ReadCommitBlob
	}
	if ctx.opts.GitExec != nil {
		return func(_ string, commit, filename string) ([]byte, bool) {
			out, ok := ctx.execGit(ctx.repoDir, []string{"show", commit + ":" + filename}, ctx.keyPath)
			if !ok {
				return nil, false
			}
			return []byte(out), true
		}
	}
	return DefaultReadSystemConfigCommitBlob
}

func loadAcceptedDurableSet(ctx *syncContext) (map[string][]byte, bool) {
	readBlob := acceptedCommitBlobReader(ctx)
	out := make(map[string][]byte, len(SystemConfigDurableFilenames))
	for _, filename := range SystemConfigDurableFilenames {
		data, ok := readBlob(ctx.repoDir, "HEAD", filename)
		if !ok {
			return nil, false
		}
		out[filename] = data
	}
	return out, true
}

func writeAcceptedDirtyFiles(ctx *syncContext, dirtyPaths map[string]bool, accepted map[string][]byte) bool {
	for _, filename := range SystemConfigDurableFilenames {
		if !dirtyPaths[filename] {
			continue
		}
		data, ok := accepted[filename]
		if !ok {
			return false
		}
		if err := atomicfile.ReplaceFileAtomically(filepath.Join(ctx.repoDir, filename), data, 0o600); err != nil {
			return false
		}
	}
	return true
}

func changedRejectedCandidateResult(ctx *syncContext, errorCode string, policyPaths []string, candidateFP string) SyncResult {
	recordSyncError(ctx.openclawDir, errorCode, ctx.now, true)
	ctx.logFn(fmt.Sprintf("[system_config] %s: rejected durable files changed before restore; scheduling another pass", ctx.slug))
	return SyncResult{
		Committed:            false,
		Pushed:               false,
		Pending:              true,
		Rejected:             true,
		ErrorCode:            errorCode,
		PolicyPaths:          policyPaths,
		ProcessedFingerprint: candidateFP,
	}
}

func rejectedDeletionResult(ctx *syncContext) SyncResult {
	durablePaths := map[string]bool{
		OpenClawConfigFilename:        true,
		SystemConfigMetadataFilename:  true,
		SystemConfigGitignoreFilename: true,
	}
	deletedFP := durableFilesFingerprint(ctx.repoDir)
	accepted, acceptedOK := loadAcceptedDurableSet(ctx)
	if durableFilesFingerprint(ctx.repoDir) != deletedFP {
		return changedRejectedCandidateResult(ctx, "openclaw-json-missing", nil, ctx.initialFingerprint)
	}
	if !acceptedOK || !writeAcceptedDirtyFiles(ctx, durablePaths, accepted) {
		recordSyncError(ctx.openclawDir, validationRestoreFailed, ctx.now, true)
		ctx.logFn(fmt.Sprintf("[system_config] %s: deleted config restore failed", ctx.slug))
		return SyncResult{
			Skipped:   validationRestoreFailed,
			Committed: false,
			Pushed:    false,
			Rejected:  true,
			ErrorCode: validationRestoreFailed,
		}
	}
	recordSyncError(ctx.openclawDir, "openclaw-json-missing", ctx.now, true)
	ctx.logFn(fmt.Sprintf("[system_config] %s: rejected config deletion and restored accepted durable set", ctx.slug))
	return SyncResult{
		Committed:            false,
		Pushed:               false,
		Rejected:             true,
		ErrorCode:            "openclaw-json-missing",
		ProcessedFingerprint: SystemConfigFingerprint(ctx.repoConfigPath),
	}
}

func rejectedCandidateResult(
	ctx *syncContext,
	candidateContents []byte,
	candidateFP, candidateDurableFP string,
	dirtyPaths map[string]bool,
	err error,
) SyncResult {
	stamp := strings.NewReplacer(":", "-", ".", "-").Replace(ctx.now().UTC().Format("2006-01-02T15:04:05.000Z"))
	rejectedDir := filepath.Join(ctx.openclawDir, "rejected_config")
	_ = os.MkdirAll(rejectedDir, 0o700)
	_ = os.WriteFile(filepath.Join(rejectedDir, fmt.Sprintf("openclaw.%s.json", stamp)), candidateContents, 0o600)

	errorCode := "validation-failed"
	var policyPaths []string
	var policyErr *PlatformInvariantPolicyError
	if errors.As(err, &policyErr) {
		errorCode = policyErr.Code
		policyPaths = policyErr.Paths
	}
	if durableFilesFingerprint(ctx.repoDir) != candidateDurableFP {
		return changedRejectedCandidateResult(ctx, errorCode, policyPaths, candidateFP)
	}
	accepted, acceptedOK := loadAcceptedDurableSet(ctx)
	if durableFilesFingerprint(ctx.repoDir) != candidateDurableFP {
		return changedRejectedCandidateResult(ctx, errorCode, policyPaths, candidateFP)
	}
	if !acceptedOK || !writeAcceptedDirtyFiles(ctx, dirtyPaths, accepted) {
		if ctx.opts.DurablePolicy {
			recordSyncError(ctx.openclawDir, validationRestoreFailed, ctx.now, true)
		}
		ctx.logFn(fmt.Sprintf("[system_config] %s: validation failed and accepted config restore failed", ctx.slug))
		return SyncResult{
			Skipped:   validationRestoreFailed,
			Committed: false,
			Pushed:    false,
			Rejected:  true,
			ErrorCode: validationRestoreFailed,
		}
	}
	recordSyncError(ctx.openclawDir, errorCode, ctx.now, true)
	policySuffix := ""
	if len(policyPaths) > 0 {
		policySuffix = ": " + strings.Join(policyPaths, ", ")
	}
	ctx.logFn(fmt.Sprintf("[system_config] %s: rejected config restored (%s%s)", ctx.slug, errorCode, policySuffix))
	return SyncResult{
		Committed:            false,
		Pushed:               false,
		Rejected:             true,
		ErrorCode:            errorCode,
		PolicyPaths:          policyPaths,
		ProcessedFingerprint: SystemConfigFingerprint(ctx.repoConfigPath),
	}
}

func validateCandidate(ctx *syncContext, dirtyPaths map[string]bool) (string, string, *SyncResult) {
	candidateContents, err := os.ReadFile(ctx.repoConfigPath)
	if err != nil {
		res := rejectedDeletionResult(ctx)
		return "", "", &res
	}
	candidateFP := fingerprintContents(candidateContents)
	candidateDurableFP := durableFilesFingerprint(ctx.repoDir)

	err = func() error {
		parsed, pErr := parseJSONObject(candidateContents)
		if pErr != nil {
			return pErr
		}
		if ctx.opts.DurablePolicy {
			if err := AssertPlatformInvariants(parsed, ctx.lookup); err != nil {
				return err
			}
		}
		if dirtyPaths[SystemConfigMetadataFilename] {
			metaRaw, err := os.ReadFile(filepath.Join(ctx.repoDir, SystemConfigMetadataFilename))
			if err != nil {
				return err
			}
			if err := AssertSystemConfigMetadata(string(metaRaw)); err != nil {
				return err
			}
		}
		if dirtyPaths[SystemConfigGitignoreFilename] {
			ignRaw, err := os.ReadFile(filepath.Join(ctx.repoDir, SystemConfigGitignoreFilename))
			if err != nil {
				return err
			}
			if err := AssertSystemConfigGitignore(string(ignRaw)); err != nil {
				return err
			}
		}
		if ctx.opts.ValidateConfig != nil {
			return ctx.opts.ValidateConfig(ctx.repoConfigPath)
		}
		return nil
	}()
	if err != nil {
		res := rejectedCandidateResult(ctx, candidateContents, candidateFP, candidateDurableFP, dirtyPaths, err)
		return "", "", &res
	}
	return SystemConfigFingerprint(ctx.repoConfigPath), durableFilesFingerprint(ctx.repoDir), nil
}

func committedPushFailure(ctx *syncContext, source CommitSource, stagedFP string) SyncResult {
	if ctx.opts.DurablePolicy {
		rel, head, _ := inspectRemoteRelation(ctx.repoDir, ctx.keyPath, ctx.execGit)
		errorCode := "push-failed"
		if rel == "conflict" {
			errorCode = "non-fast-forward-conflict"
		}
		recordSyncError(ctx.openclawDir, errorCode, ctx.now, false)
		ctx.logFn(fmt.Sprintf("[system_config] %s: %s push failed (%s)", ctx.slug, source, errorCode))
		res := SyncResult{
			Committed:      true,
			Pushed:         false,
			Pending:        true,
			ErrorCode:      errorCode,
			AcceptedCommit: head,
		}
		if ctx.pushWhenClean {
			res.ProcessedFingerprint = stagedFP
		}
		return res
	}
	ctx.logFn(fmt.Sprintf("[system_config] %s: %s push failed", ctx.slug, source))
	res := SyncResult{
		Committed: true,
		Pushed:    false,
		Pending:   true,
	}
	if ctx.pushWhenClean {
		res.ProcessedFingerprint = stagedFP
	}
	return res
}

func committedPushSuccess(ctx *syncContext, source CommitSource, stagedFP string) SyncResult {
	acceptedCommit, commitOK := ctx.execGit(ctx.repoDir, []string{"rev-parse", "HEAD"}, ctx.keyPath)
	if ctx.opts.DurablePolicy && (!commitOK || !gitSHARe.MatchString(acceptedCommit)) {
		recordSyncError(ctx.openclawDir, acceptedHeadUnavailable, ctx.now, false)
		res := SyncResult{
			Committed: true,
			Pushed:    true,
			Pending:   true,
			ErrorCode: acceptedHeadUnavailable,
		}
		if ctx.pushWhenClean {
			res.ProcessedFingerprint = stagedFP
		}
		return res
	}
	if ctx.opts.DurablePolicy && commitOK && gitSHARe.MatchString(acceptedCommit) {
		recordSyncSuccess(ctx.openclawDir, acceptedCommit, stagedFP, ctx.lookup, ctx.now)
	}
	ctx.logFn(fmt.Sprintf("[system_config] %s: %s pushed openclaw.json changes", ctx.slug, source))
	res := SyncResult{
		Committed: true,
		Pushed:    true,
	}
	if ctx.pushWhenClean {
		res.Pending = false
		res.ProcessedFingerprint = stagedFP
	}
	if commitOK && gitSHARe.MatchString(acceptedCommit) {
		res.AcceptedCommit = acceptedCommit
		res.ConfigHash = stagedFP
	}
	return res
}

func commitValidatedCandidate(ctx *syncContext, validatedFP, validatedDurableFP string) SyncResult {
	if _, ok := ctx.execGit(ctx.repoDir, append([]string{"add"}, SystemConfigPathspecArgs...), ctx.keyPath); !ok {
		if ctx.opts.DurablePolicy {
			recordSyncError(ctx.openclawDir, "stage-failed", ctx.now, false)
		}
		ctx.logFn(fmt.Sprintf("[system_config] %s: staging openclaw.json failed", ctx.slug))
		res := SyncResult{
			Skipped:   "stage-failed",
			Committed: false,
			Pushed:    false,
		}
		if ctx.opts.DurablePolicy {
			res.ErrorCode = "stage-failed"
		}
		if ctx.pushWhenClean {
			res.Pending = true
			res.ProcessedFingerprint = validatedFP
		}
		return res
	}
	stagedFP := SystemConfigFingerprint(ctx.repoConfigPath)
	if stagedFP != validatedFP || durableFilesFingerprint(ctx.repoDir) != validatedDurableFP {
		ctx.logFn(fmt.Sprintf("[system_config] %s: openclaw.json changed while staging; scheduling another pass", ctx.slug))
		return SyncResult{
			Committed:            false,
			Pushed:               false,
			Pending:              true,
			ProcessedFingerprint: validatedFP,
		}
	}
	source := ctx.opts.Source
	if source == "" {
		source = CommitSourceAutoWatch
	}
	commitArgs, err := AttributedCommitArgs(
		fmt.Sprintf("%s: sync openclaw config %s", source, ctx.now().UTC().Format("2006-01-02T15:04:05.000Z")),
		source,
		ctx.lookup,
		ctx.opts.ExpectedRemoteCommit,
	)
	committed := false
	if err == nil {
		_, committed = ctx.execGit(ctx.repoDir, commitArgs, ctx.keyPath)
	}
	if !committed {
		if ctx.opts.DurablePolicy {
			recordSyncError(ctx.openclawDir, "commit-failed", ctx.now, false)
		}
		ctx.logFn(fmt.Sprintf("[system_config] %s: %s commit failed", ctx.slug, source))
		res := SyncResult{
			Committed: false,
			Pushed:    false,
		}
		if ctx.opts.DurablePolicy {
			res.ErrorCode = "commit-failed"
		}
		if ctx.pushWhenClean {
			res.Pending = true
			res.ProcessedFingerprint = stagedFP
		}
		return res
	}
	_, pushed := ctx.execGit(ctx.repoDir, []string{"push", "origin", "main"}, ctx.keyPath)
	if !pushed && pullRebaseRemote(ctx) {
		_, pushed = ctx.execGit(ctx.repoDir, []string{"push", "origin", "main"}, ctx.keyPath)
	}
	if !pushed {
		return committedPushFailure(ctx, source, stagedFP)
	}
	return committedPushSuccess(ctx, source, stagedFP)
}

func stageProjectedPreferenceCommit(ctx *syncContext, updated map[string]any, parent string) (string, error) {
	tempDir, err := os.MkdirTemp("", "octogee-config-edit-")
	if err != nil {
		return "", err
	}
	stage := func() string {
		cfgPath := filepath.Join(tempDir, OpenClawConfigFilename)
		raw, err := marshalCleanIndentedJSON(updated)
		if err != nil {
			return ""
		}
		if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
			return ""
		}
		blob, ok := ctx.execGit(ctx.repoDir, []string{"hash-object", "-w", cfgPath}, ctx.keyPath)
		if !ok || !gitSHARe.MatchString(blob) {
			return ""
		}
		if _, ok := ctx.execGit(ctx.repoDir, []string{"read-tree", parent}, ctx.keyPath); !ok {
			return ""
		}
		if _, ok := ctx.execGit(ctx.repoDir, []string{"update-index", "--cacheinfo", fmt.Sprintf("100644,%s,%s", blob, OpenClawConfigFilename)}, ctx.keyPath); !ok {
			return ""
		}
		tree, ok := ctx.execGit(ctx.repoDir, []string{"write-tree"}, ctx.keyPath)
		if !ok || !gitSHARe.MatchString(tree) {
			return ""
		}
		source := ctx.opts.Source
		if source == "" {
			source = CommitSourceAutoWatch
		}
		args, err := AttributedCommitArgs(string(source)+": sync durable OpenClaw preferences", source, ctx.lookup, "")
		if err != nil {
			return ""
		}
		commitTreeArgs := append([]string{"commit-tree", tree, "-p", parent}, args[1:]...)
		commit, ok := ctx.execGit(ctx.repoDir, commitTreeArgs, ctx.keyPath)
		if !ok || !gitSHARe.MatchString(commit) {
			return ""
		}
		return commit
	}
	commit := stage()
	_, indexRestored := ctx.execGit(ctx.repoDir, []string{"read-tree", parent}, ctx.keyPath)
	_ = os.RemoveAll(tempDir)
	if !indexRestored {
		ctx.logFn(fmt.Sprintf("[system_config] %s: projected config index reset failed", ctx.slug))
		return "", errors.New("Could not reset the system config index to its accepted revision")
	}
	return commit, nil
}

func projectedSyncFailure(ctx *syncContext, errorCode string) SyncResult {
	recordSyncError(ctx.openclawDir, errorCode, ctx.now, false)
	ctx.logFn(fmt.Sprintf("[system_config] %s: projected preference sync failed (%s)", ctx.slug, errorCode))
	return SyncResult{
		Pushed:               false,
		Committed:            false,
		Pending:              true,
		ErrorCode:            errorCode,
		ProcessedFingerprint: ctx.initialFingerprint,
	}
}

func stageProjectedEdits(ctx *syncContext, state *ProjectedConfigState) (*SyncResult, error) {
	blobBytes, ok := acceptedCommitBlobReader(ctx)(ctx.repoDir, state.Revision, OpenClawConfigFilename)
	if !ok {
		res := projectedSyncFailure(ctx, "projected-config-invalid")
		return &res, nil
	}
	desired := readTrackedConfigObject(string(blobBytes))
	effBytes, err := os.ReadFile(ctx.repoConfigPath)
	var effective map[string]any
	if err == nil {
		effective = readTrackedConfigObject(string(effBytes))
	}
	if desired == nil || effective == nil {
		res := projectedSyncFailure(ctx, "projected-config-invalid")
		return &res, nil
	}
	edits := MergeProjectedConfigEdits(desired, state.Effective, effective, state.AgentIDs)
	if jsonEqual(edits, desired) {
		return nil, nil
	}
	if err := AssertPlatformInvariants(effective, ctx.lookup); err != nil {
		res := projectedSyncFailure(ctx, "projected-edit-rejected")
		res.Rejected = true
		return &res, nil
	}
	if ctx.opts.ValidateConfig != nil {
		if err := ctx.opts.ValidateConfig(ctx.repoConfigPath); err != nil {
			res := projectedSyncFailure(ctx, "projected-edit-rejected")
			res.Rejected = true
			return &res, nil
		}
	} else {
		if err := AssertPrivateRuntimeConfig(ctx.openclawDir, effective, ctx.lookup); err != nil {
			res := projectedSyncFailure(ctx, "projected-edit-rejected")
			res.Rejected = true
			return &res, nil
		}
	}
	if SystemConfigFingerprint(ctx.repoConfigPath) != ctx.initialFingerprint {
		res := projectedSyncFailure(ctx, "projected-config-changed")
		return &res, nil
	}
	commit, err := stageProjectedPreferenceCommit(ctx, edits, state.Revision)
	if err != nil {
		return nil, err
	}
	if commit == "" {
		res := projectedSyncFailure(ctx, "projected-commit-failed")
		return &res, nil
	}
	snap, err := PreferencesSnapshot(effective, state.AgentIDs)
	if err != nil {
		res := projectedSyncFailure(ctx, "projected-commit-failed")
		return &res, nil
	}
	state.Pending = &ProjectedPending{Commit: commit, Effective: snap}
	if err := writeProjectedConfigState(ctx.openclawDir, *state); err != nil {
		return nil, err
	}
	return nil, nil
}

func finalizeProjectedCommit(ctx *syncContext, state *ProjectedConfigState, head, remote string) *SyncResult {
	if state.Pending == nil {
		res := projectedSyncFailure(ctx, "projected-commit-failed")
		return &res
	}
	commit := state.Pending.Commit
	effective := state.Pending.Effective
	if remote != commit {
		_, _ = ctx.execGit(ctx.repoDir, []string{"push", fmt.Sprintf("--force-with-lease=%s:%s", MainRef, state.Revision), "origin", commit + ":" + MainRef}, ctx.keyPath)
		lsOut, lsOK := ctx.execGit(ctx.repoDir, []string{"ls-remote", "origin", MainRef}, ctx.keyPath)
		remote = remoteHeadFromLsRemote(lsOut, lsOK)
	}
	if remote != commit {
		res := projectedSyncFailure(ctx, "projected-push-unconfirmed")
		return &res
	}
	if head != commit {
		if _, ok := ctx.execGit(ctx.repoDir, []string{"update-ref", "HEAD", commit, state.Revision}, ctx.keyPath); !ok {
			res := projectedSyncFailure(ctx, "projected-checkout-reconcile-failed")
			return &res
		}
	}
	if _, ok := ctx.execGit(ctx.repoDir, []string{"read-tree", commit}, ctx.keyPath); !ok {
		res := projectedSyncFailure(ctx, "projected-checkout-reconcile-failed")
		return &res
	}
	if err := writeProjectedConfigState(ctx.openclawDir, ProjectedConfigState{
		Slug:      state.Slug,
		Revision:  commit,
		AgentIDs:  state.AgentIDs,
		Effective: effective,
		Omissions: state.Omissions,
	}); err != nil {
		res := projectedSyncFailure(ctx, "projected-checkout-reconcile-failed")
		return &res
	}
	return nil
}

func matchesProjectedRevision(state *ProjectedConfigState, revision string, ok bool) bool {
	if !ok || revision == "" {
		return false
	}
	if revision == state.Revision {
		return true
	}
	return state.Pending != nil && revision == state.Pending.Commit
}

func syncProjectedPreferences(ctx *syncContext, state *ProjectedConfigState) (SyncResult, error) {
	if ctx.opts.ExpectedRemoteCommit != "" && ctx.opts.ExpectedRemoteCommit != state.Revision {
		return projectedSyncFailure(ctx, "projected-revision-mismatch"), nil
	}
	head, headOK := ctx.execGit(ctx.repoDir, []string{"rev-parse", "HEAD"}, ctx.keyPath)
	lsOut, lsOK := ctx.execGit(ctx.repoDir, []string{"ls-remote", "origin", MainRef}, ctx.keyPath)
	remote := remoteHeadFromLsRemote(lsOut, lsOK)
	if remote == "" || !matchesProjectedRevision(state, remote, true) || !matchesProjectedRevision(state, head, headOK) {
		return projectedSyncFailure(ctx, "projected-revision-mismatch"), nil
	}
	hadPending := state.Pending != nil
	if state.Pending == nil {
		refusal, err := stageProjectedEdits(ctx, state)
		if err != nil {
			return SyncResult{}, err
		}
		if refusal != nil {
			return *refusal, nil
		}
		hadPending = state.Pending != nil
	}
	acceptedCommit := state.Revision
	if state.Pending != nil {
		acceptedCommit = state.Pending.Commit
		if refusal := finalizeProjectedCommit(ctx, state, head, remote); refusal != nil {
			return *refusal, nil
		}
	}
	configHash := SystemConfigFingerprint(ctx.repoConfigPath)
	if configHash != ctx.initialFingerprint {
		return projectedSyncFailure(ctx, "projected-config-changed"), nil
	}
	recordSyncSuccess(ctx.openclawDir, acceptedCommit, configHash, ctx.lookup, ctx.now)
	return SyncResult{
		Committed:            hadPending,
		Pushed:               true,
		AcceptedCommit:       acceptedCommit,
		ConfigHash:           configHash,
		ProcessedFingerprint: configHash,
	}, nil
}

func platformDrivenCheckpoint(ctx *syncContext) bool {
	src := ctx.opts.Source
	if src == "" {
		src = CommitSourceAutoWatch
	}
	return ctx.opts.DurablePolicy && platformDrivenCheckpointSources[src]
}

func ReconcilePlatformProjectionsAtPath(repoConfigPath, slug string, lookup func(string) string, logFn func(string)) {
	raw, err := os.ReadFile(repoConfigPath)
	if err != nil {
		return
	}
	obj := readTrackedConfigObject(string(raw))
	if obj == nil {
		return
	}
	changedPaths, err := ReconcilePlatformProjections(obj, lookup)
	if err != nil || len(changedPaths) == 0 {
		return
	}
	reread, err := os.ReadFile(repoConfigPath)
	if err != nil || !bytes.Equal(reread, raw) {
		logFn(fmt.Sprintf("[system_config] %s: skipped projection reconcile — config changed while reconciling (%s)", slug, strings.Join(changedPaths, ", ")))
		return
	}
	next, err := marshalCleanIndentedJSON(obj)
	if err != nil {
		return
	}
	if err := atomicfile.ReplaceFileAtomically(repoConfigPath, next, 0o600); err != nil {
		return
	}
	logFn(fmt.Sprintf("[system_config] %s: reconciled platform-owned projections before checkpoint (%s)", slug, strings.Join(changedPaths, ", ")))
}

func syncPreparedSystemConfig(ctx *syncContext) SyncResult {
	if _, err := os.Stat(ctx.repoConfigPath); errors.Is(err, os.ErrNotExist) {
		return rejectedDeletionResult(ctx)
	}
	if platformDrivenCheckpoint(ctx) {
		ReconcilePlatformProjectionsAtPath(ctx.repoConfigPath, ctx.slug, ctx.lookup, ctx.logFn)
	}
	statusArgs := append([]string{"status", "--porcelain", "--"}, SystemConfigPathspecArgs...)
	dirty, ok := ctx.execGit(ctx.repoDir, statusArgs, ctx.keyPath)
	if !ok {
		return syncStatusFailure(ctx)
	}
	if dirty == "" {
		return syncCleanSystemConfig(ctx)
	}
	dirtyPaths := durableDirtyPaths(dirty)
	validatedFP, validatedDurableFP, refusal := validateCandidate(ctx, dirtyPaths)
	if refusal != nil {
		return *refusal
	}
	return commitValidatedCandidate(ctx, validatedFP, validatedDurableFP)
}

func convergeExpectedRemoteSystemConfig(ctx *syncContext) *SyncResult {
	if ctx.opts.ExpectedRemoteCommit == "" {
		return nil
	}
	convergeFn := ctx.opts.ConvergeRemoteCommit
	if convergeFn == nil {
		convergeFn = ConvergeSystemConfigToRemoteCommit
	}
	readBlob := ctx.opts.ReadCommitBlob
	if readBlob == nil && ctx.opts.GitExec == nil {
		readBlob = DefaultReadSystemConfigCommitBlob
	}
	conv := convergeFn(RemoteConvergenceOptions{
		Slug:           ctx.slug,
		OpenClawDir:    ctx.openclawDir,
		RepoDir:        ctx.repoDir,
		ConfigPath:     ctx.repoConfigPath,
		ExpectedCommit: ctx.opts.ExpectedRemoteCommit,
		LookupEnv:      ctx.lookup,
		GitExec:        ctx.execGit,
		ValidateConfig: ctx.opts.ValidateConfig,
		KeyPath:        ctx.keyPath,
		ReadCommitBlob: readBlob,
	})
	if conv.Outcome != ConvergenceUnavailable {
		return nil
	}
	if ctx.opts.DurablePolicy {
		recordSyncError(ctx.openclawDir, conv.ErrorCode, ctx.now, false)
	}
	ctx.logFn(fmt.Sprintf("[system_config] %s: migration convergence failed (%s)", ctx.slug, conv.ErrorCode))
	return &SyncResult{
		Committed: false,
		Pushed:    false,
		Pending:   true,
		ErrorCode: conv.ErrorCode,
	}
}

func syncSystemConfigUnlocked(slug string, opts SyncOptions, pushWhenClean bool) (SyncResult, error) {
	if !identity.IsValidUsername(slug) {
		return SyncResult{Skipped: "invalid-builder-slug"}, nil
	}
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	repoDir := SystemConfigDir(openclawDir)
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return SyncResult{Skipped: "checkout-unavailable"}, nil
	}
	repoConfigPath := SystemConfigPath(openclawDir)
	if opts.SetRepoSshCommand != nil {
		_ = opts.SetRepoSshCommand(repoDir, slug)
	} else {
		_ = setSystemConfigRepoSshCommand(repoDir, slug, lookup)
	}
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	logFn := resolveLogFn(opts.Log)
	execGit := systemConfigGitRunner(slug, broker, lookup, logFn, opts.GitExec)
	keyPath := ""
	if opts.UserSshKeyPath != nil {
		keyPath = opts.UserSshKeyPath(slug)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ctx := &syncContext{
		slug:               slug,
		opts:               opts,
		pushWhenClean:      pushWhenClean,
		logFn:              logFn,
		now:                nowFn,
		lookup:             lookup,
		openclawDir:        openclawDir,
		repoDir:            repoDir,
		repoConfigPath:     repoConfigPath,
		initialFingerprint: SystemConfigFingerprint(repoConfigPath),
		execGit:            execGit,
		keyPath:            keyPath,
	}
	projected, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return SyncResult{}, err
	}
	if projected != nil {
		return syncProjectedPreferences(ctx, projected)
	}
	if failure := convergeExpectedRemoteSystemConfig(ctx); failure != nil {
		return *failure, nil
	}
	return syncPreparedSystemConfig(ctx), nil
}

func syncSystemConfig(slug string, opts SyncOptions, pushWhenClean bool) (SyncResult, error) {
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	_, dirErr := os.Stat(openclawDir)
	if !identity.IsValidUsername(slug) || dirErr != nil || opts.LockHeld {
		return syncSystemConfigUnlocked(slug, opts, pushWhenClean)
	}
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: openclawDir})
	if err != nil || lease == nil {
		return SyncResult{
			Skipped:              "sync-locked",
			Committed:            false,
			Pushed:               false,
			Pending:              true,
			ProcessedFingerprint: SystemConfigFingerprint(SystemConfigPath(openclawDir)),
		}, nil
	}
	defer func() { _ = lease.Release() }()
	return syncSystemConfigUnlocked(slug, opts, pushWhenClean)
}

func PushDirtySystemConfigForSlug(slug string, opts SyncOptions) (SyncResult, error) {
	return syncSystemConfig(slug, opts, false)
}

func SyncSystemConfigForSlug(slug string, opts SyncOptions) (SyncResult, error) {
	return syncSystemConfig(slug, opts, true)
}

func AuditSystemConfigForSlug(slug string, opts AuditOptions) (AuditResult, error) {
	if !identity.IsValidUsername(slug) {
		return AuditResult{State: StateUnavailable, NeedsSync: false, ErrorCode: "invalid-builder-slug"}, nil
	}
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	repoDir := SystemConfigDir(openclawDir)
	configPath := SystemConfigPath(openclawDir)
	if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
		return AuditResult{State: StateUnavailable, NeedsSync: false, ErrorCode: "checkout-unavailable"}, nil
	}
	if _, err := os.Stat(configPath); err != nil {
		return AuditResult{State: StateError, NeedsSync: true, ErrorCode: "openclaw-json-missing"}, nil
	}
	broker := opts.Broker
	if broker == nil {
		broker = giteabroker.NewClient(giteabroker.ClientOptions{LookupEnv: lookup})
	}
	execGit := systemConfigGitRunner(slug, broker, lookup, nil, opts.GitExec)
	keyPath := ""
	if opts.UserSshKeyPath != nil {
		keyPath = opts.UserSshKeyPath(slug)
	}
	head, headOK := execGit(repoDir, []string{"rev-parse", "HEAD"}, keyPath)
	headTree, headTreeOK := execGit(repoDir, []string{"rev-parse", "HEAD^{tree}"}, keyPath)
	indexTree, indexTreeOK := execGit(repoDir, []string{"write-tree"}, keyPath)
	worktree, worktreeOK := execGit(repoDir, append([]string{"status", "--porcelain", "--"}, SystemConfigPathspecArgs...), keyPath)
	lsOut, lsOK := execGit(repoDir, []string{"ls-remote", "origin", MainRef}, keyPath)
	remoteHead := remoteHeadFromLsRemote(lsOut, lsOK)
	configHash := SystemConfigFingerprint(configPath)

	complete := headOK && head != "" && remoteHead != "" && headTreeOK && headTree != "" && indexTreeOK && indexTree != "" && worktreeOK
	projection, err := ReadProjectedConfigState(openclawDir, slug)
	if err != nil {
		return AuditResult{}, err
	}
	if projection != nil && complete {
		raw, err := os.ReadFile(configPath)
		var cfg map[string]any
		if err == nil {
			cfg = readTrackedConfigObject(string(raw))
		}
		needsSync := cfg == nil || projection.Pending != nil || head != projection.Revision || remoteHead != projection.Revision
		if !needsSync {
			snap, sErr := PreferencesSnapshot(cfg, projection.AgentIDs)
			if sErr != nil || !jsonEqual(snap, projection.Effective) {
				needsSync = true
			}
		}
		st := StateClean
		if needsSync {
			st = StateDirty
		}
		return AuditResult{
			State:         st,
			NeedsSync:     needsSync,
			Head:          head,
			RemoteHead:    remoteHead,
			ConfigHash:    configHash,
			WorktreeDirty: needsSync,
		}, nil
	}
	if !complete {
		return AuditResult{
			State:      StateError,
			NeedsSync:  true,
			Head:       head,
			RemoteHead: remoteHead,
			HeadTree:   headTree,
			IndexTree:  indexTree,
			ConfigHash: configHash,
			ErrorCode:  "git-audit-unavailable",
		}, nil
	}
	if head != remoteHead {
		mb, mbOK := execGit(repoDir, []string{"merge-base", head, remoteHead}, keyPath)
		if !mbOK || mb != remoteHead {
			return AuditResult{
				State:         StateError,
				NeedsSync:     true,
				Head:          head,
				RemoteHead:    remoteHead,
				HeadTree:      headTree,
				IndexTree:     indexTree,
				WorktreeDirty: len(worktree) > 0,
				ConfigHash:    configHash,
				ErrorCode:     "non-fast-forward-conflict",
			}, nil
		}
	}
	status := ReadFullStatus(openclawDir)
	statusHash, hasStatusHash := status["configHash"].(string)
	worktreeDirty := len(worktree) > 0
	needsSync := worktreeDirty || indexTree != headTree || head != remoteHead || (hasStatusHash && statusHash != "sha256:"+configHash)
	st := StateClean
	if needsSync {
		st = StateDirty
	}
	return AuditResult{
		State:         st,
		NeedsSync:     needsSync,
		Head:          head,
		RemoteHead:    remoteHead,
		HeadTree:      headTree,
		IndexTree:     indexTree,
		WorktreeDirty: worktreeDirty,
		ConfigHash:    configHash,
	}, nil
}

func CheckpointDurableSystemConfigForSlug(slug string, opts SyncOptions) (SyncResult, error) {
	lookup := resolveEnvLookup(opts.LookupEnv)
	openclawDir := opts.OpenClawDir
	if openclawDir == "" {
		openclawDir = OpenClawDir(lookup)
	}
	logFn := resolveLogFn(opts.Log)
	if rtProj, _ := sysconfiglease.IsSystemConfigRuntimeProjection(openclawDir, slug); rtProj {
		acceptedCommit, err := ReadDurableSystemConfigHeadForSlug(slug, AuditOptions{
			OpenClawDir: openclawDir,
			Broker:      opts.Broker,
			GitExec:     opts.GitExec,
			LookupEnv:   lookup,
		})
		if err != nil {
			return SyncResult{}, err
		}
		logFn(fmt.Sprintf("[system_config] %s: config publication is paused; retaining accepted commit %s", slug, acceptedCommit))
		return SyncResult{Committed: false, Pushed: true, AcceptedCommit: acceptedCommit}, nil
	}
	syncOpts := opts
	syncOpts.DurablePolicy = true
	if syncOpts.Source == "" {
		if syncOpts.ExpectedRemoteCommit != "" {
			syncOpts.Source = CommitSourceMigrationCheckpoint
		} else {
			syncOpts.Source = CommitSourceAutoWatch
		}
	}
	result, err := SyncSystemConfigForSlug(slug, syncOpts)
	if err != nil {
		return SyncResult{}, err
	}
	if !result.Pushed || result.Pending || result.Rejected || result.Skipped != "" || result.ErrorCode != "" || result.AcceptedCommit == "" {
		return SyncResult{}, &SystemConfigCheckpointError{Result: result}
	}
	return result, nil
}

func AgentIDsFromConfigMap(config map[string]any) []string {
	return agentIDsFromConfigMap(config)
}

func agentIDsFromConfigMap(config map[string]any) []string {
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return nil
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		ids := make([]string, 0, len(entries))
		for id, entry := range entries {
			if id != "" && entry != nil {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
		return ids
	}
	list, ok := agents["list"].([]any)
	if !ok {
		return nil
	}
	ids := make([]string, 0, len(list))
	for _, item := range list {
		rec, ok := item.(map[string]any)
		if !ok || rec == nil {
			continue
		}
		if id, ok := rec["id"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func AssertHeldRestoreConfigContents(contents string, restoredSlug string) error {
	cfg, err := parseJSONObject([]byte(contents))
	if err != nil {
		return err
	}
	agents := agentIDsFromConfigMap(cfg)
	heldRoster := false
	if restoredSlug == "" {
		heldRoster = len(agents) == 1 && agents[0] == SafeDefaultAgentID
	} else {
		hasDefault := false
		allOwned := true
		for _, a := range agents {
			if a == SafeDefaultAgentID {
				hasDefault = true
			} else if !AgentIDBelongsToSlug(a, restoredSlug) {
				allOwned = false
				break
			}
		}
		heldRoster = hasDefault && allOwned
	}
	cron, _ := cfg["cron"].(map[string]any)
	cronDisabled := cron != nil && cron["enabled"] == false
	anyChannelEnabled := false
	if channels, ok := cfg["channels"].(map[string]any); ok && channels != nil {
		for _, chRaw := range channels {
			ch, ok := chRaw.(map[string]any)
			if !ok || ch == nil {
				continue
			}
			if ch["enabled"] != false {
				anyChannelEnabled = true
				break
			}
			if accounts, ok := ch["accounts"].(map[string]any); ok && accounts != nil {
				for _, accRaw := range accounts {
					acc, ok := accRaw.(map[string]any)
					if ok && acc != nil && acc["enabled"] != false {
						anyChannelEnabled = true
						break
					}
				}
			}
		}
	}
	if !heldRoster || !cronDisabled || anyChannelEnabled {
		return errors.New("Fresh isolated restore requires a held gateway with its expected roster and all effects disabled")
	}
	return nil
}

func isRegularHeldConfigFileName(name string) bool {
	return heldRuntimeConfigFileRe.MatchString(name)
}

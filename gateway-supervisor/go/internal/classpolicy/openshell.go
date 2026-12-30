package classpolicy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	openShellPluginID          = "openshell"
	defaultOpenShellConfigPath = "/etc/octogee/openshell/openclaw-sandbox.json"
	defaultOpenShellCommand    = "openshell"
	openShellMaxTimeoutSeconds = 2147000
	openShellEgressRequestTool = "octogee_openshell_egress_request"
)

var (
	openShellWorkspaceRe         = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$`)
	openShellManagedRemotePathRe = regexp.MustCompile(`^/(?:sandbox|agent)(?:/|$)`)

	openShellAllowedModes = map[string]bool{
		"mirror": true,
		"remote": true,
	}
	openShellAllowedScopes = map[string]bool{
		"session": true,
		"agent":   true,
		"shared":  true,
	}
	openShellAllowedWorkspaceAccess = map[string]bool{
		"rw":   true,
		"ro":   true,
		"none": true,
	}
)

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x1f || c == 0x7f {
			return true
		}
	}
	return false
}

func hasUnicodeWhitespace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

func validateOpenShellToken(v any, label string, rejectLeadingDash bool) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s: %s must be a non-empty string", policyErrorPrefix, label)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || hasControlChars(trimmed) || hasUnicodeWhitespace(trimmed) {
		return "", fmt.Errorf("%s: %s must be a non-empty single-line token without whitespace", policyErrorPrefix, label)
	}
	if rejectLeadingDash && strings.HasPrefix(trimmed, "-") {
		return "", fmt.Errorf("%s: %s must not start with \"-\"", policyErrorPrefix, label)
	}
	return trimmed, nil
}

func validateOpenShellAbsolutePath(v any, label string, rejectHiddenSegments bool) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%s: %s must be an absolute path", policyErrorPrefix, label)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || hasControlChars(trimmed) {
		return "", fmt.Errorf("%s: %s must be a single-line absolute path", policyErrorPrefix, label)
	}
	if slices.Contains(strings.Split(trimmed, "/"), "..") {
		return "", fmt.Errorf("%s: %s must not contain parent directory traversal", policyErrorPrefix, label)
	}
	normalized := path.Clean(trimmed)
	if normalized == "/" {
		return "", fmt.Errorf("%s: %s must reference a file", policyErrorPrefix, label)
	}
	if rejectHiddenSegments {
		for _, seg := range strings.Split(normalized, "/") {
			if strings.HasPrefix(seg, ".") {
				return "", fmt.Errorf("%s: %s must not contain hidden segment %q", policyErrorPrefix, label, seg)
			}
		}
	}
	return normalized, nil
}

func validateOpenShellPolicyPath(v any, label string) (string, error) {
	return validateOpenShellAbsolutePath(v, label, true)
}

func validateOpenShellWorkspaceName(v any, rejectDefault bool) (string, error) {
	s, ok := v.(string)
	if !ok || !openShellWorkspaceRe.MatchString(s) || strings.Contains(s, "--") {
		return "", fmt.Errorf(
			"%s: invalid OpenShell workspace %q: use 1-19 lowercase letters, digits, or single hyphens",
			policyErrorPrefix, fmt.Sprint(v),
		)
	}
	if rejectDefault && s == "default" {
		return "", fmt.Errorf("%s: OpenShell workspace \"default\" is forbidden in isolated multi-tenant mode", policyErrorPrefix)
	}
	return s, nil
}

func deriveSharedOpenShellWorkspaceName(agentID string) (string, error) {
	if strings.TrimSpace(agentID) == "" {
		return "", fmt.Errorf("%s: OpenShell workspace derivation requires a non-empty agentId", policyErrorPrefix)
	}
	sum := sha256.Sum256([]byte(agentID))
	digest := hex.EncodeToString(sum[:])[:15]
	return validateOpenShellWorkspaceName("ocw-"+digest, true)
}

func validateOpenShellManagedRemoteDir(v any, label string) (string, error) {
	normalized, err := validateOpenShellAbsolutePath(v, label, false)
	if err != nil {
		return "", err
	}
	if !openShellManagedRemotePathRe.MatchString(normalized) {
		return "", fmt.Errorf("%s: %s must stay under /sandbox or /agent", policyErrorPrefix, label)
	}
	if slices.Contains(strings.Split(normalized, "/"), ".git") {
		return "", fmt.Errorf("%s: %s must not reference .git", policyErrorPrefix, label)
	}
	return normalized, nil
}

func validateOpenShellTimeoutSeconds(v any, label string) (int, error) {
	trimmed, err := validateOpenShellToken(v, label, false)
	if err != nil {
		return 0, err
	}
	if !digitsOnlyRe.MatchString(trimmed) {
		return 0, fmt.Errorf("%s: %s must be a positive integer", policyErrorPrefix, label)
	}
	seconds, err := strconv.Atoi(trimmed)
	if err != nil || seconds < 1 || seconds > openShellMaxTimeoutSeconds {
		return 0, fmt.Errorf("%s: %s must be between 1 and %d", policyErrorPrefix, label, openShellMaxTimeoutSeconds)
	}
	return seconds, nil
}

func containsForbiddenSecretMaterial(v any) bool {
	if arr, ok := v.([]any); ok {
		for _, item := range arr {
			if containsForbiddenSecretMaterial(item) {
				return true
			}
		}
		return false
	}
	rec := objectValue(v)
	if rec == nil {
		return false
	}
	if isSecretRef(rec) {
		return true
	}
	for k, child := range rec {
		if inlineSecretKeys[k] || containsForbiddenSecretMaterial(child) {
			return true
		}
	}
	return false
}

func stripAgentSandboxOverrides(config map[string]any) {
	stripOne := func(raw any) {
		entry := objectValue(raw)
		if entry == nil {
			return
		}
		if tools := objectValue(entry["tools"]); tools != nil {
			if execCfg := objectValue(tools["exec"]); execCfg != nil {
				delete(execCfg, "host")
			}
		}
		delete(entry, "sandbox")
	}
	agents := objectValue(config["agents"])
	if agents == nil {
		return
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			stripOne(item)
		}
	}
	if entries := objectValue(agents["entries"]); entries != nil {
		for _, item := range entries {
			stripOne(item)
		}
	}
}

func readIsolatedOpenShellFragment(fragmentPath string) (map[string]any, error) {
	f, err := os.OpenFile(fragmentPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: OpenShell config fragment unavailable at %s (%v)", policyErrorPrefix, fragmentPath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: OpenShell config fragment unavailable at %s (%v)", policyErrorPrefix, fragmentPath, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: OpenShell config fragment at %s is not a regular file", policyErrorPrefix, fragmentPath)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%s: OpenShell config fragment at %s is not valid JSON (%v)", policyErrorPrefix, fragmentPath, err)
	}
	fragment := objectValue(parsed)
	if fragment == nil {
		return nil, fmt.Errorf("%s: OpenShell config fragment at %s must be a JSON object", policyErrorPrefix, fragmentPath)
	}
	return fragment, nil
}

func validateIsolatedOpenShellFragment(fragment map[string]any, fragmentPath string) (map[string]any, map[string]any, error) {
	var sandbox map[string]any
	if agents := objectValue(fragment["agents"]); agents != nil {
		if defaults := objectValue(agents["defaults"]); defaults != nil {
			sandbox = objectValue(defaults["sandbox"])
		}
	}
	if sandbox == nil {
		return nil, nil, fmt.Errorf("%s: %s missing agents.defaults.sandbox", policyErrorPrefix, fragmentPath)
	}
	if sandbox["backend"] != openShellPluginID {
		return nil, nil, fmt.Errorf("%s: %s agents.defaults.sandbox.backend must be %q", policyErrorPrefix, fragmentPath, openShellPluginID)
	}
	if sandbox["mode"] != "all" {
		return nil, nil, fmt.Errorf("%s: %s agents.defaults.sandbox.mode must be \"all\"", policyErrorPrefix, fragmentPath)
	}
	if rawScope, exists := sandbox["scope"]; exists {
		sc, ok := rawScope.(string)
		if !ok || !openShellAllowedScopes[sc] {
			return nil, nil, fmt.Errorf("%s: %s has invalid agents.defaults.sandbox.scope %q", policyErrorPrefix, fragmentPath, fmt.Sprint(rawScope))
		}
	}
	if rawWA, exists := sandbox["workspaceAccess"]; exists {
		wa, ok := rawWA.(string)
		if !ok || !openShellAllowedWorkspaceAccess[wa] {
			return nil, nil, fmt.Errorf("%s: %s has invalid agents.defaults.sandbox.workspaceAccess %q", policyErrorPrefix, fragmentPath, fmt.Sprint(rawWA))
		}
	}

	var openshellEntry map[string]any
	if plugins := objectValue(fragment["plugins"]); plugins != nil {
		if entries := objectValue(plugins["entries"]); entries != nil {
			openshellEntry = objectValue(entries[openShellPluginID])
		}
	}
	if openshellEntry == nil || openshellEntry["enabled"] != true {
		return nil, nil, fmt.Errorf("%s: %s plugins.entries.openshell.enabled must be true", policyErrorPrefix, fragmentPath)
	}
	pluginCfg := objectValue(openshellEntry["config"])
	if pluginCfg == nil || pluginCfg["autoProviders"] != false {
		return nil, nil, fmt.Errorf("%s: %s plugins.entries.openshell.config.autoProviders must be false", policyErrorPrefix, fragmentPath)
	}
	if rawMode, exists := pluginCfg["mode"]; exists {
		m, ok := rawMode.(string)
		if !ok || !openShellAllowedModes[m] {
			return nil, nil, fmt.Errorf("%s: %s has invalid plugins.entries.openshell.config.mode %q", policyErrorPrefix, fragmentPath, fmt.Sprint(rawMode))
		}
	}
	if _, err := validateOpenShellPolicyPath(pluginCfg["policy"], fragmentPath+" plugins.entries.openshell.config.policy"); err != nil {
		return nil, nil, err
	}
	if _, err := validateOpenShellWorkspaceName(pluginCfg["workspace"], false); err != nil {
		return nil, nil, err
	}
	if _, err := validateOpenShellToken(pluginCfg["from"], "OpenShell sandbox image", true); err != nil {
		return nil, nil, err
	}

	var elevated map[string]any
	if tools := objectValue(fragment["tools"]); tools != nil {
		elevated = objectValue(tools["elevated"])
	}
	if elevated == nil || elevated["enabled"] != false {
		return nil, nil, fmt.Errorf("%s: %s tools.elevated.enabled must be false", policyErrorPrefix, fragmentPath)
	}
	if containsForbiddenSecretMaterial(sandbox) ||
		containsForbiddenSecretMaterial(openshellEntry) ||
		containsForbiddenSecretMaterial(elevated) {
		return nil, nil, fmt.Errorf("%s: %s must not contain inline secrets or SecretRefs", policyErrorPrefix, fragmentPath)
	}
	return sandbox, openshellEntry, nil
}

func withdrawManagedBuilderOpenShell(config map[string]any) {
	var prior map[string]any
	var entries map[string]any
	plugins := objectValue(config["plugins"])
	if plugins != nil {
		entries = objectValue(plugins["entries"])
		if entries != nil {
			if osEntry := objectValue(entries[openShellPluginID]); osEntry != nil {
				prior = objectValue(osEntry["config"])
			}
		}
	}
	var defaults map[string]any
	if agents := objectValue(config["agents"]); agents != nil {
		defaults = objectValue(agents["defaults"])
	}
	var sandbox map[string]any
	if defaults != nil {
		sandbox = objectValue(defaults["sandbox"])
	}
	if prior != nil &&
		prior["gateway"] == "openshell" &&
		prior["gatewayEndpoint"] == "https://127.0.0.1:17670" &&
		prior["policy"] == "/etc/octogee/openshell/policy.yaml" &&
		sandbox != nil && sandbox["backend"] == openShellPluginID {
		delete(defaults, "sandbox")
		delete(entries, openShellPluginID)
		if allow, ok := plugins["allow"].([]any); ok {
			plugins["allow"] = removeTools(allow, []string{openShellPluginID})
		}
		tools := ensureObject(config, "tools")
		tools["exec"] = map[string]any{"mode": "deny"}
		tools["deny"] = addTools(tools["deny"], []string{"exec", "process"})
		removeIsolatedToolCapabilities(config, []string{openShellEgressRequestTool})
	}
}

func applyIsolatedOpenShellPolicy(config map[string]any, lookup func(string) string) error {
	if strings.TrimSpace(lookup("OCTOGEE_SANDBOX_BACKEND")) != openShellPluginID {
		withdrawManagedBuilderOpenShell(config)
		return nil
	}
	rawPath := strings.TrimSpace(lookup("OCTOGEE_OPENSHELL_CONFIG_PATH"))
	if rawPath == "" {
		rawPath = defaultOpenShellConfigPath
	}
	fragmentPath, err := validateOpenShellAbsolutePath(rawPath, "OCTOGEE_OPENSHELL_CONFIG_PATH", false)
	if err != nil {
		return err
	}
	fragment, err := readIsolatedOpenShellFragment(fragmentPath)
	if err != nil {
		return err
	}
	sandbox, openshellEntry, err := validateIsolatedOpenShellFragment(fragment, fragmentPath)
	if err != nil {
		return err
	}
	agents := ensureObject(config, "agents")
	defaults := ensureObject(agents, "defaults")
	defaults["sandbox"] = sysconfig.CloneValue(sandbox)

	plugins := ensureObject(config, "plugins")
	entries := ensureObject(plugins, "entries")
	entries[openShellPluginID] = sysconfig.CloneValue(openshellEntry)
	if allow, ok := plugins["allow"].([]any); ok {
		plugins["allow"] = addUnique(allow, openShellPluginID)
	}

	tools := ensureObject(config, "tools")
	tools["elevated"] = map[string]any{"enabled": false}
	execCfg := map[string]any{}
	if existingExec := objectValue(tools["exec"]); existingExec != nil {
		maps.Copy(execCfg, existingExec)
	}
	execCfg["host"] = "sandbox"
	tools["exec"] = execCfg

	addIsolatedToolCapabilities(config, []string{openShellEgressRequestTool})
	stripAgentSandboxOverrides(config)
	disableAgentElevatedTools(config)
	return nil
}

func isSharedOpenShellEnabled(lookup func(string) string) bool {
	staged := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_STAGED"))
	if staged != "" {
		return staged == "true"
	}
	return strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_ENABLED")) == "true"
}

func applySharedOpenShellPolicy(config map[string]any, lookup func(string) string) error {
	if !isSharedOpenShellEnabled(lookup) {
		if agents := objectValue(config["agents"]); agents != nil {
			if defaults := objectValue(agents["defaults"]); defaults != nil {
				if sandbox := objectValue(defaults["sandbox"]); sandbox != nil && sandbox["backend"] == openShellPluginID {
					delete(defaults, "sandbox")
				}
			}
		}
		return nil
	}

	if strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_WORKSPACE")) != "" {
		return fmt.Errorf("%s: OCTOGEE_SHARED_OPENSHELL_WORKSPACE is forbidden on shared gateways; every customer agent requires an isolated workspace override", policyErrorPrefix)
	}
	if rawMode := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_MODE")); rawMode != "" && rawMode != "remote" {
		return fmt.Errorf("%s: shared OpenShell requires mode \"remote\" (%q is forbidden)", policyErrorPrefix, rawMode)
	}
	if rawAuto := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_AUTO_PROVIDERS")); rawAuto != "" && rawAuto != "false" {
		return fmt.Errorf("%s: shared OpenShell requires autoProviders=false", policyErrorPrefix)
	}

	var endpointInput any
	if v := lookup("OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT"); v != "" {
		endpointInput = v
	}
	gatewayEndpoint, err := validateOpenShellToken(endpointInput, "OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT", true)
	if err != nil {
		return err
	}

	var policyInput any
	if v := lookup("OCTOGEE_SHARED_OPENSHELL_POLICY"); v != "" {
		policyInput = v
	}
	policy, err := validateOpenShellPolicyPath(policyInput, "OCTOGEE_SHARED_OPENSHELL_POLICY")
	if err != nil {
		return err
	}

	var imageInput any
	if v := lookup("OCTOGEE_SHARED_OPENSHELL_IMAGE"); v != "" {
		imageInput = v
	}
	from, err := validateOpenShellToken(imageInput, "OCTOGEE_SHARED_OPENSHELL_IMAGE", true)
	if err != nil {
		return err
	}

	var imageAllowlist map[string]bool
	if rawAllow := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST")); rawAllow != "" {
		imageAllowlist = map[string]bool{}
		for _, part := range strings.Split(rawAllow, ",") {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			validated, err := validateOpenShellToken(trimmed, "OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST", true)
			if err != nil {
				return err
			}
			imageAllowlist[validated] = true
		}
		if len(imageAllowlist) == 0 {
			return fmt.Errorf("%s: OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST must contain at least one image", policyErrorPrefix)
		}
		if !imageAllowlist[from] {
			return fmt.Errorf("%s: OCTOGEE_SHARED_OPENSHELL_IMAGE %q is not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST", policyErrorPrefix, from)
		}
	}

	command := defaultOpenShellCommand
	if rawCmd := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_COMMAND")); rawCmd != "" {
		command, err = validateOpenShellToken(rawCmd, "OCTOGEE_SHARED_OPENSHELL_COMMAND", true)
		if err != nil {
			return err
		}
	}

	var gatewayName string
	if rawGW := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_GATEWAY")); rawGW != "" {
		gatewayName, err = validateOpenShellToken(rawGW, "OCTOGEE_SHARED_OPENSHELL_GATEWAY", true)
		if err != nil {
			return err
		}
	}

	var timeoutSeconds int
	hasTimeout := false
	if rawTO := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_TIMEOUT_SECONDS")); rawTO != "" {
		timeoutSeconds, err = validateOpenShellTimeoutSeconds(rawTO, "OCTOGEE_SHARED_OPENSHELL_TIMEOUT_SECONDS")
		if err != nil {
			return err
		}
		hasTimeout = true
	}

	var remoteWorkspaceDir string
	if rawRWD := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_REMOTE_WORKSPACE_DIR")); rawRWD != "" {
		remoteWorkspaceDir, err = validateOpenShellManagedRemoteDir(rawRWD, "OCTOGEE_SHARED_OPENSHELL_REMOTE_WORKSPACE_DIR")
		if err != nil {
			return err
		}
	}

	var remoteAgentWorkspaceDir string
	if rawRAWD := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_REMOTE_AGENT_WORKSPACE_DIR")); rawRAWD != "" {
		remoteAgentWorkspaceDir, err = validateOpenShellManagedRemoteDir(rawRAWD, "OCTOGEE_SHARED_OPENSHELL_REMOTE_AGENT_WORKSPACE_DIR")
		if err != nil {
			return err
		}
	}

	envAgentImages := map[string]string{}
	if rawAgentImages := strings.TrimSpace(lookup("OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES")); rawAgentImages != "" {
		var parsed any
		if err := json.Unmarshal([]byte(rawAgentImages), &parsed); err != nil {
			return fmt.Errorf("%s: OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES must be valid JSON (%v)", policyErrorPrefix, err)
		}
		rec := objectValue(parsed)
		if rec == nil {
			return fmt.Errorf("%s: OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES must be a JSON object", policyErrorPrefix)
		}
		for agentID, rawImg := range rec {
			validated, err := validateOpenShellToken(rawImg, "OCTOGEE_SHARED_OPENSHELL_AGENT_IMAGES."+agentID, true)
			if err != nil {
				return err
			}
			if imageAllowlist != nil && !imageAllowlist[validated] {
				return fmt.Errorf("%s: image %q for agent %q is not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST", policyErrorPrefix, validated, agentID)
			}
			envAgentImages[agentID] = validated
		}
	}

	customerAgentIDs := configuredUserAgentIDs(config)
	sort.Strings(customerAgentIDs)

	agentOverrides := map[string]any{}
	seenWorkspaces := map[string]bool{}
	for _, agentID := range customerAgentIDs {
		ws, err := deriveSharedOpenShellWorkspaceName(agentID)
		if err != nil {
			return err
		}
		if seenWorkspaces[ws] {
			return fmt.Errorf("%s: OpenShell workspace collision %q for agent %q", policyErrorPrefix, ws, agentID)
		}
		seenWorkspaces[ws] = true
		img := from
		if custom, ok := envAgentImages[agentID]; ok {
			img = custom
		}
		agentOverrides[agentID] = map[string]any{
			"workspace":     ws,
			"policy":        policy,
			"from":          img,
			"autoProviders": false,
		}
	}

	agents := ensureObject(config, "agents")
	defaults := ensureObject(agents, "defaults")
	defaults["sandbox"] = map[string]any{
		"mode":            "all",
		"backend":         openShellPluginID,
		"scope":           "agent",
		"workspaceAccess": "rw",
	}
	stripAgentSandboxOverrides(config)

	pluginCfg := map[string]any{
		"command":                  command,
		"gatewayEndpoint":          gatewayEndpoint,
		"mode":                     "remote",
		"autoProviders":            false,
		"requireIsolatedWorkspace": true,
		"policy":                   policy,
		"from":                     from,
		"agentOverrides":           agentOverrides,
	}
	if gatewayName != "" {
		pluginCfg["gateway"] = gatewayName
	}
	if hasTimeout {
		pluginCfg["timeoutSeconds"] = timeoutSeconds
	}
	if remoteWorkspaceDir != "" {
		pluginCfg["remoteWorkspaceDir"] = remoteWorkspaceDir
	}
	if remoteAgentWorkspaceDir != "" {
		pluginCfg["remoteAgentWorkspaceDir"] = remoteAgentWorkspaceDir
	}

	plugins := ensureObject(config, "plugins")
	entries := ensureObject(plugins, "entries")
	entries[openShellPluginID] = map[string]any{
		"enabled": true,
		"config":  pluginCfg,
	}

	tools := objectValue(config["tools"])
	elevated := objectValue(tools["elevated"])
	if elevated == nil || elevated["enabled"] != false {
		return fmt.Errorf("%s: shared OpenShell requires tools.elevated.enabled=false", policyErrorPrefix)
	}

	if allow, ok := plugins["allow"].([]any); ok {
		plugins["allow"] = addUnique(allow, openShellPluginID)
	} else {
		plugins["allow"] = []any{openShellPluginID}
	}
	return nil
}

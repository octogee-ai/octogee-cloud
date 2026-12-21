package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

const (
	OpenShellBackend                        = "openshell"
	OpenShellDefaultWorkspace               = "octogee"
	OpenShellDefaultMode                    = "mirror"
	OpenShellDefaultScope                   = "session"
	OpenShellDefaultWorkspaceAccess         = "rw"
	OpenShellDefaultRemoteWorkspaceDir      = "/sandbox/workspace"
	OpenShellDefaultRemoteAgentWorkspaceDir = "/sandbox/agent"
	OpenShellDefaultTimeoutSeconds          = 180
	OpenShellMaxTimeoutSeconds              = 2147000
	OpenShellHardRequirementLandlock        = "hard_requirement"
	OpenShellStateSubdir                    = "openshell"
	OpenShellContainerConfigDir             = "/etc/octogee/openshell"
	OpenShellPolicyFilename                 = "policy.yaml"
	OpenShellAppliedPolicyFilename          = "applied-policy.sha256"
	OpenShellConfigFilename                 = "openclaw-sandbox.json"
	OpenShellProvidersSubdir                = "providers"
	OpenShellPolicyLabel                    = "ai.octogee.openshell-policy"
	OpenShellSandboxCgroupParent            = "octosandboxes.slice"
)

var (
	OpenShellDefaultReadOnlyPaths = []string{
		"/usr",
		"/lib",
		"/lib64",
		"/proc",
		"/dev/urandom",
		"/etc",
		"/opt",
	}
	OpenShellDefaultReadWritePaths = []string{
		"/sandbox",
		"/tmp",
		"/dev/null",
	}

	openshellWorkspaceRe      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,17}[a-z0-9])?$`)
	openshellProviderNameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	openshellCredentialNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
	openshellEnvVarRe         = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	openshellPolicyKeyRe      = regexp.MustCompile(`^[a-z0-9_]+$`)
	openshellRemoteDirRe      = regexp.MustCompile(`^/(?:sandbox|agent)(?:/|$)`)
	openshellHexLiteralRe     = regexp.MustCompile(`^0[xX][0-9a-fA-F]+$`)
	openshellDNSLabelRe       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	openshellAllDigitsRe      = regexp.MustCompile(`^[0-9]+$`)

	openshellAllowedCategories = map[string]bool{
		"agent":          true,
		"data":           true,
		"inference":      true,
		"other":          true,
		"source_control": true,
	}
	openshellAllowedHTTPMethods = map[string]bool{
		"GET":     true,
		"HEAD":    true,
		"OPTIONS": true,
		"POST":    true,
		"PUT":     true,
		"PATCH":   true,
		"DELETE":  true,
	}
	openshellAllowedProtocols = map[string]bool{
		"rest":    true,
		"graphql": true,
		"http":    true,
		"https":   true,
	}
	openshellAllowedAccess = map[string]bool{
		"read-only":  true,
		"read-write": true,
		"full":       true,
	}
	openshellAllowedModes = map[string]bool{
		"mirror": true,
		"remote": true,
	}
	openshellAllowedScopes = map[string]bool{
		"session": true,
		"agent":   true,
		"shared":  true,
	}
	openshellAllowedWorkspaceAccess = map[string]bool{
		"rw":   true,
		"ro":   true,
		"none": true,
	}

	openshellIPv4LinkLocalPrefix = netip.MustParsePrefix("169.254.0.0/16")
	openshellIPv6LinkLocalPrefix = netip.MustParsePrefix("fe80::/10")

	openshellForbiddenMetadataHosts = map[string]bool{
		"metadata":                 true,
		"metadata.goog":            true,
		"metadata.google.internal": true,
	}

	openshellForbiddenHostPathPrefixes = []string{
		"/var/run/secrets",
		"/var/run/docker.sock",
		"/run/secrets",
		"/run/octogee-desktop-control",
		"/run/octogee-desktop-vnc",
		"/run/user",
		"/srv/octogee/tokens",
	}

	openshellForbiddenExactOrChildPaths = []string{
		"/etc/octogee-registry-credentials",
	}

	openshellForbiddenSandboxEnvKeys = []string{
		"GITHUB_TOKEN",
		"GH_TOKEN",
		"REQUESTY_API_KEY",
		"OPENAI_API_KEY",
		"ANTHROPIC_API_KEY",
		"MATTERMOST_BOT_TOKEN",
		"SLACK_BOT_TOKEN",
		"SLACK_APP_TOKEN",
		"MSTEAMS_APP_PASSWORD",
		"OPENCLAW_GATEWAY_TOKEN",
		"OPENCLAW_AGENT_STORE_DSN",
		"INTERNAL_SERVICE_KEY",
		"OCTOGEE_REGISTRY_CREDENTIALS",
		"GOOGLE_APPLICATION_CREDENTIALS",
	}
)

type OpenShellHTTPRule struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

type OpenShellNetworkPolicy struct {
	Key        string              `json:"key"`
	Name       string              `json:"name,omitempty"`
	Host       string              `json:"host"`
	Port       int                 `json:"port"`
	Protocol   string              `json:"protocol,omitempty"`
	Access     string              `json:"access,omitempty"`
	AllowedIPs []string            `json:"allowedIps,omitempty"`
	Rules      []OpenShellHTTPRule `json:"rules,omitempty"`
	Binaries   []string            `json:"binaries"`
}

type OpenShellPolicyConfig struct {
	LandlockMode    string                   `json:"landlockMode,omitempty"`
	ReadOnlyPaths   []string                 `json:"readOnlyPaths,omitempty"`
	ReadWritePaths  []string                 `json:"readWritePaths,omitempty"`
	NetworkPolicies []OpenShellNetworkPolicy `json:"networkPolicies,omitempty"`
}

type OpenShellProviderProfile struct {
	ID             string              `json:"id"`
	DisplayName    string              `json:"displayName,omitempty"`
	Description    string              `json:"description,omitempty"`
	Category       string              `json:"category,omitempty"`
	CredentialName string              `json:"credentialName,omitempty"`
	EnvVar         string              `json:"envVar"`
	Host           string              `json:"host"`
	Port           int                 `json:"port,omitempty"`
	AllowedIPs     []string            `json:"allowedIps,omitempty"`
	Rules          []OpenShellHTTPRule `json:"rules,omitempty"`
	Binaries       []string            `json:"binaries"`
}

type GatewayVmOpenShellConfig struct {
	Backend                 string                     `json:"backend"`
	Image                   string                     `json:"image"`
	Workspace               string                     `json:"workspace,omitempty"`
	Mode                    string                     `json:"mode,omitempty"`
	Scope                   string                     `json:"scope,omitempty"`
	WorkspaceAccess         string                     `json:"workspaceAccess,omitempty"`
	Gateway                 string                     `json:"gateway,omitempty"`
	GatewayEndpoint         string                     `json:"gatewayEndpoint,omitempty"`
	Command                 string                     `json:"command,omitempty"`
	PolicyPath              string                     `json:"policyPath,omitempty"`
	Providers               []string                   `json:"providers,omitempty"`
	ProviderProfiles        []OpenShellProviderProfile `json:"providerProfiles,omitempty"`
	Policy                  *OpenShellPolicyConfig     `json:"policy,omitempty"`
	RemoteWorkspaceDir      string                     `json:"remoteWorkspaceDir,omitempty"`
	RemoteAgentWorkspaceDir string                     `json:"remoteAgentWorkspaceDir,omitempty"`
	TimeoutSeconds          int                        `json:"timeoutSeconds,omitempty"`
	GPU                     bool                       `json:"gpu,omitempty"`
}

type OpenShellSandboxSettings struct {
	Mode            string `json:"mode"`
	Backend         string `json:"backend"`
	Scope           string `json:"scope"`
	WorkspaceAccess string `json:"workspaceAccess"`
}

type OpenShellAgentsDefaults struct {
	Sandbox OpenShellSandboxSettings `json:"sandbox"`
}

type OpenShellAgentsSection struct {
	Defaults OpenShellAgentsDefaults `json:"defaults"`
}

type OpenShellPluginConfig struct {
	From                    string   `json:"from"`
	Mode                    string   `json:"mode"`
	Workspace               string   `json:"workspace"`
	Policy                  string   `json:"policy"`
	Providers               []string `json:"providers"`
	AutoProviders           bool     `json:"autoProviders"`
	RemoteWorkspaceDir      string   `json:"remoteWorkspaceDir"`
	RemoteAgentWorkspaceDir string   `json:"remoteAgentWorkspaceDir"`
	TimeoutSeconds          int      `json:"timeoutSeconds"`
	Gateway                 string   `json:"gateway,omitempty"`
	GatewayEndpoint         string   `json:"gatewayEndpoint,omitempty"`
	Command                 string   `json:"command,omitempty"`
	GPU                     bool     `json:"gpu,omitempty"`
}

type OpenShellPluginEntry struct {
	Enabled bool                  `json:"enabled"`
	Config  OpenShellPluginConfig `json:"config"`
}

type OpenShellPluginsSection struct {
	Allow   []string                        `json:"allow"`
	Entries map[string]OpenShellPluginEntry `json:"entries"`
}

type OpenShellElevatedTools struct {
	Enabled bool `json:"enabled"`
}

type OpenShellToolsSection struct {
	Elevated OpenShellElevatedTools `json:"elevated"`
}

type OpenShellOpenClawFragment struct {
	Agents  OpenShellAgentsSection  `json:"agents"`
	Plugins OpenShellPluginsSection `json:"plugins"`
	Tools   OpenShellToolsSection   `json:"tools"`
}

type MaterializedOpenShellState struct {
	Dir                      string
	PolicyHostPath           string
	PolicyContainerPath      string
	ConfigHostPath           string
	ConfigContainerPath      string
	ProviderProfileHostPaths map[string]string
	Fingerprint              string
	PolicyFingerprint        string
	Changed                  bool
	PolicyChanged            bool
	PolicyReloadNeeded       bool
}

type OpenShellEnvHygieneResult struct {
	OK       bool
	Findings []string
}

func hasControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func hasWhitespace(s string) bool {
	return strings.ContainsAny(s, " \t\r\n\v\f\x00")
}

func assertSingleLineText(value, label string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" || hasControlChars(text) {
		return "", fmt.Errorf("%s must be non-empty single-line text without control characters", label)
	}
	return text, nil
}

func assertAbsolutePath(value, label string) (string, error) {
	if value == "" || !strings.HasPrefix(value, "/") || hasControlChars(value) {
		return "", fmt.Errorf("%s must be a single-line absolute path", label)
	}
	for _, seg := range strings.Split(value, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%s must not contain parent directory traversal", label)
		}
	}
	return value, nil
}

func ValidateOpenShellPolicyPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	checked, err := assertAbsolutePath(trimmed, "openshell policy path")
	if err != nil {
		return "", err
	}
	cleaned := path.Clean(checked)
	if cleaned == "/" {
		return "", errors.New("openshell policy path must reference a file")
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, ".") {
			return "", fmt.Errorf("openshell policy path %q must not contain hidden dot-directory segment %q (snap confinement)", p, seg)
		}
	}
	return cleaned, nil
}

func OpenShellHostStateDir(stateRoot string) (string, error) {
	root := strings.TrimSpace(stateRoot)
	if _, err := assertAbsolutePath(root, "stateRoot"); err != nil {
		return "", err
	}
	dir := path.Clean(root) + "/" + OpenShellStateSubdir
	if _, err := ValidateOpenShellPolicyPath(dir + "/" + OpenShellPolicyFilename); err != nil {
		return "", err
	}
	return dir, nil
}

func ValidateOpenShellWorkspace(name string) (string, error) {
	if !openshellWorkspaceRe.MatchString(name) || strings.Contains(name, "--") {
		return "", fmt.Errorf("invalid OpenShell workspace %q: use 1-19 lowercase letters, digits, or single hyphens", name)
	}
	return name, nil
}

func validateOpenShellProviders(providers []string) ([]string, error) {
	unique := make([]string, 0, len(providers))
	seen := make(map[string]bool, len(providers))
	for _, raw := range providers {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !openshellProviderNameRe.MatchString(name) {
			return nil, fmt.Errorf("invalid OpenShell provider name %q", name)
		}
		if !seen[name] {
			seen[name] = true
			unique = append(unique, name)
		}
	}
	return unique, nil
}

func validateOpenShellPort(port int, label string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid %s port: %d", label, port)
	}
	return nil
}

func validateOpenShellHost(host, label string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" || hasWhitespace(trimmed) {
		return "", fmt.Errorf("invalid %s host %q", label, host)
	}
	if strings.ContainsAny(trimmed, "[]") {
		return "", fmt.Errorf("invalid %s host %q: bracketed IPv6 literals are not allowed; use bare IPv6 address", label, host)
	}
	lower := strings.TrimSuffix(strings.ToLower(trimmed), ".")
	if lower == "" || lower == "*" || strings.Contains(lower, "*") {
		return "", fmt.Errorf("invalid %s host %q: wildcard hosts are not allowed", label, host)
	}
	if openshellForbiddenMetadataHosts[lower] ||
		strings.HasSuffix(lower, ".metadata.google.internal") ||
		strings.HasSuffix(lower, ".metadata.goog") {
		return "", fmt.Errorf("forbidden %s host %q: VM metadata service must remain default-deny", label, host)
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		if addr.Zone() != "" {
			return "", fmt.Errorf("invalid %s host %q: IPv6 zone identifiers are not allowed", label, host)
		}
		unmapped := addr.Unmap()
		if unmapped.IsUnspecified() {
			return "", fmt.Errorf("invalid %s host %q: unspecified address is not allowed", label, host)
		}
		if openshellIPv4LinkLocalPrefix.Contains(unmapped) || openshellIPv6LinkLocalPrefix.Contains(unmapped) {
			return "", fmt.Errorf("forbidden %s host %q: link-local/metadata range 169.254.0.0/16 and fe80::/10 must remain default-deny", label, host)
		}
		return trimmed, nil
	}
	if len(lower) > 253 {
		return "", fmt.Errorf("invalid %s host %q", label, host)
	}
	labels := strings.Split(lower, ".")
	for _, lbl := range labels {
		if !openshellDNSLabelRe.MatchString(lbl) || openshellHexLiteralRe.MatchString(lbl) {
			return "", fmt.Errorf("invalid %s host %q", label, host)
		}
	}
	if openshellAllDigitsRe.MatchString(labels[len(labels)-1]) {
		return "", fmt.Errorf("invalid %s host %q: ambiguous numeric host literal", label, host)
	}
	return trimmed, nil
}

func validateOpenShellAllowedIPs(ips []string, label string) ([]string, error) {
	if len(ips) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(ips))
	for _, raw := range ips {
		entry := strings.TrimSpace(raw)
		if entry == "" || hasWhitespace(entry) {
			return nil, fmt.Errorf("invalid %s allowed_ip %q", label, raw)
		}
		var prefix netip.Prefix
		if strings.Contains(entry, "/") {
			p, err := netip.ParsePrefix(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid %s allowed_ip CIDR %q", label, raw)
			}
			addr := p.Addr()
			if addr.Is4In6() {
				bits := p.Bits() - 96
				if bits < 0 {
					bits = 0
				}
				p = netip.PrefixFrom(addr.Unmap(), bits)
			}
			prefix = p.Masked()
		} else {
			addr, err := netip.ParseAddr(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid %s allowed_ip %q", label, raw)
			}
			unmapped := addr.Unmap()
			prefix = netip.PrefixFrom(unmapped, unmapped.BitLen())
		}
		if prefix.Overlaps(openshellIPv4LinkLocalPrefix) || prefix.Overlaps(openshellIPv6LinkLocalPrefix) {
			return nil, fmt.Errorf("forbidden %s allowed_ip %q: must not overlap VM metadata/link-local range (169.254.169.254)", label, raw)
		}
		out = append(out, entry)
	}
	return out, nil
}

func validateOpenShellBinaries(binaries []string, label string) ([]string, error) {
	if len(binaries) == 0 {
		return nil, fmt.Errorf("%s must declare at least one allowed binary path", label)
	}
	out := make([]string, 0, len(binaries))
	for _, bin := range binaries {
		checked, err := assertAbsolutePath(bin, "binary in "+label)
		if err != nil {
			return nil, err
		}
		if hasWhitespace(checked) || strings.ContainsAny(checked, "[]{},#\"'") {
			return nil, fmt.Errorf("invalid binary path %q in %s", bin, label)
		}
		out = append(out, checked)
	}
	return out, nil
}

func pathsOverlap(a, b string) bool {
	if a == b || a == "/" || b == "/" {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validateOpenShellFilesystemPath(p, label string, writable bool) (string, error) {
	if strings.TrimSpace(p) != p || strings.Contains(p, "#") {
		return "", fmt.Errorf("invalid %s %q: must not contain leading/trailing whitespace or YAML comment characters (#)", label, p)
	}
	checked, err := assertAbsolutePath(p, label)
	if err != nil {
		return "", err
	}
	cleaned := path.Clean(checked)
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".git" || seg == ".ssh" {
			return "", fmt.Errorf("forbidden %s %q: host %s directories must not be exposed inside sandbox", label, p, seg)
		}
	}
	for _, forbidden := range openshellForbiddenHostPathPrefixes {
		if pathsOverlap(cleaned, forbidden) {
			return "", fmt.Errorf("forbidden %s %q: overlaps restricted host path %q", label, p, forbidden)
		}
	}
	for _, forbidden := range openshellForbiddenExactOrChildPaths {
		if cleaned == forbidden || strings.HasPrefix(cleaned, forbidden+"/") {
			return "", fmt.Errorf("forbidden %s %q: host secret path must not be exposed inside sandbox", label, p)
		}
	}
	if writable && pathsOverlap(cleaned, "/etc") {
		return "", fmt.Errorf("forbidden %s %q: /etc must not be writable inside sandbox", label, p)
	}
	if strings.HasSuffix(cleaned, "/tokens") || strings.Contains(cleaned, "/tokens/") {
		return "", fmt.Errorf("forbidden %s %q: projected token directory must not be exposed inside sandbox", label, p)
	}
	return cleaned, nil
}

func validateOpenShellRemoteDir(dir, fallback, label string) (string, error) {
	val := strings.TrimSpace(dir)
	if val == "" {
		return fallback, nil
	}
	checked, err := assertAbsolutePath(val, label)
	if err != nil {
		return "", err
	}
	cleaned := path.Clean(checked)
	if !openshellRemoteDirRe.MatchString(cleaned) {
		return "", fmt.Errorf("%s %q must be under /sandbox or /agent", label, dir)
	}
	for _, seg := range strings.Split(cleaned, "/") {
		if seg == ".git" {
			return "", fmt.Errorf("%s %q must not reference .git", label, dir)
		}
	}
	return cleaned, nil
}

func yamlQuote(s string) string {
	raw, err := marshalJSONNoEscape(s)
	if err != nil {
		return strconv.Quote(s)
	}
	return string(raw)
}

func yamlHostValue(host string) string {
	if strings.Contains(host, ":") {
		return yamlQuote(host)
	}
	return host
}

func yamlJSONList(items []string) string {
	raw, err := marshalJSONNoEscape(items)
	if err != nil {
		quoted := make([]string, len(items))
		for i, item := range items {
			quoted[i] = strconv.Quote(item)
		}
		return "[" + strings.Join(quoted, ",") + "]"
	}
	return string(raw)
}

func renderOpenShellRuleLines(rules []OpenShellHTTPRule, indent string) ([]string, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	lines := []string{indent + "rules:"}
	for _, rule := range rules {
		method := strings.ToUpper(strings.TrimSpace(rule.Method))
		rulePath := rule.Path
		if !openshellAllowedHTTPMethods[method] || !strings.HasPrefix(rulePath, "/") || strings.ContainsAny(rulePath, "\r\n\x00\"'") {
			return nil, fmt.Errorf("invalid L7 HTTP rule: method=%q path=%q", rule.Method, rule.Path)
		}
		lines = append(lines, fmt.Sprintf("%s  - allow: { method: %s, path: %s }", indent, method, yamlQuote(rulePath)))
	}
	return lines, nil
}

func renderOpenShellNetworkPolicyBlock(entry OpenShellNetworkPolicy) ([]string, error) {
	key := strings.TrimSpace(entry.Key)
	if !openshellPolicyKeyRe.MatchString(key) {
		return nil, fmt.Errorf("invalid network policy key %q", entry.Key)
	}
	host, err := validateOpenShellHost(entry.Host, key)
	if err != nil {
		return nil, err
	}
	if err := validateOpenShellPort(entry.Port, key); err != nil {
		return nil, err
	}
	binaries, err := validateOpenShellBinaries(entry.Binaries, fmt.Sprintf("network policy %q", key))
	if err != nil {
		return nil, err
	}
	nameInput := entry.Name
	if strings.TrimSpace(nameInput) == "" {
		nameInput = key
	}
	name, err := assertSingleLineText(nameInput, fmt.Sprintf("network policy name (%s)", key))
	if err != nil {
		return nil, err
	}
	protocol := strings.TrimSpace(entry.Protocol)
	if protocol == "" {
		protocol = "rest"
	}
	if !openshellAllowedProtocols[protocol] {
		return nil, fmt.Errorf("unsupported protocol %q", protocol)
	}
	allowedIPs, err := validateOpenShellAllowedIPs(entry.AllowedIPs, key)
	if err != nil {
		return nil, err
	}

	lines := []string{
		"  " + key + ":",
		"    name: " + yamlQuote(name),
		"    endpoints:",
		"      - host: " + yamlHostValue(host),
		fmt.Sprintf("        port: %d", entry.Port),
		"        protocol: " + protocol,
		"        enforcement: enforce",
	}
	if len(allowedIPs) > 0 {
		lines = append(lines, "        allowed_ips: "+yamlJSONList(allowedIPs))
	}
	if len(entry.Rules) > 0 {
		ruleLines, err := renderOpenShellRuleLines(entry.Rules, "        ")
		if err != nil {
			return nil, err
		}
		lines = append(lines, ruleLines...)
	} else {
		access := strings.TrimSpace(entry.Access)
		if access == "" {
			access = "read-only"
		}
		if !openshellAllowedAccess[access] {
			return nil, fmt.Errorf("unsupported endpoint access %q", access)
		}
		lines = append(lines, "        access: "+access)
	}
	lines = append(lines, "    binaries:")
	for _, bin := range binaries {
		lines = append(lines, "      - path: "+yamlQuote(bin))
	}
	return lines, nil
}

func RenderOpenShellPolicy(policy *OpenShellPolicyConfig) (string, error) {
	landlockMode := OpenShellHardRequirementLandlock
	roInput := OpenShellDefaultReadOnlyPaths
	rwInput := OpenShellDefaultReadWritePaths
	var networkPolicies []OpenShellNetworkPolicy

	if policy != nil {
		if strings.TrimSpace(policy.LandlockMode) != "" {
			landlockMode = strings.TrimSpace(policy.LandlockMode)
		}
		if len(policy.ReadOnlyPaths) > 0 {
			roInput = policy.ReadOnlyPaths
		}
		if len(policy.ReadWritePaths) > 0 {
			rwInput = policy.ReadWritePaths
		}
		networkPolicies = policy.NetworkPolicies
	}
	if landlockMode != OpenShellHardRequirementLandlock {
		return "", fmt.Errorf("unsupported landlockMode %q: dedicated VM sandboxes require %q", landlockMode, OpenShellHardRequirementLandlock)
	}

	ro := make([]string, 0, len(roInput))
	for _, p := range roInput {
		checked, err := validateOpenShellFilesystemPath(p, "readOnlyPath", false)
		if err != nil {
			return "", err
		}
		ro = append(ro, checked)
	}
	rw := make([]string, 0, len(rwInput))
	for _, p := range rwInput {
		checked, err := validateOpenShellFilesystemPath(p, "readWritePath", true)
		if err != nil {
			return "", err
		}
		rw = append(rw, checked)
	}

	lines := []string{
		"# Managed by Octogee Cloud OpenShell integration",
		"version: 1",
		"",
		"filesystem_policy:",
		"  include_workdir: true",
		"  read_only:",
	}
	for _, p := range ro {
		lines = append(lines, "    - "+yamlQuote(p))
	}
	lines = append(lines, "  read_write:")
	for _, p := range rw {
		lines = append(lines, "    - "+yamlQuote(p))
	}
	lines = append(lines,
		"",
		"landlock:",
		"  compatibility: "+landlockMode,
		"",
		"process:",
		"  run_as_user: sandbox",
		"  run_as_group: sandbox",
	)

	if len(networkPolicies) > 0 {
		seenKeys := make(map[string]bool, len(networkPolicies))
		lines = append(lines, "", "network_policies:")
		for _, np := range networkPolicies {
			k := strings.TrimSpace(np.Key)
			if seenKeys[k] {
				return "", fmt.Errorf("duplicate network policy key %q", k)
			}
			seenKeys[k] = true
			block, err := renderOpenShellNetworkPolicyBlock(np)
			if err != nil {
				return "", err
			}
			lines = append(lines, block...)
		}
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n"), nil
}

func RenderOpenShellProviderProfile(profile OpenShellProviderProfile) (string, error) {
	if !openshellProviderNameRe.MatchString(profile.ID) {
		return "", fmt.Errorf("invalid provider profile id %q", profile.ID)
	}
	category := strings.TrimSpace(profile.Category)
	if category == "" {
		category = "other"
	}
	if !openshellAllowedCategories[category] {
		return "", fmt.Errorf("unsupported provider profile category %q", category)
	}
	credName := strings.TrimSpace(profile.CredentialName)
	if credName == "" {
		credName = "api_token"
	}
	if !openshellCredentialNameRe.MatchString(credName) {
		return "", fmt.Errorf("invalid provider credentialName %q", credName)
	}
	if !openshellEnvVarRe.MatchString(profile.EnvVar) {
		return "", fmt.Errorf("invalid provider credential envVar %q", profile.EnvVar)
	}
	displayInput := profile.DisplayName
	if strings.TrimSpace(displayInput) == "" {
		displayInput = profile.ID
	}
	displayName, err := assertSingleLineText(displayInput, "provider displayName")
	if err != nil {
		return "", err
	}
	descInput := profile.Description
	if strings.TrimSpace(descInput) == "" {
		descInput = "Scoped credential provider managed by OpenShell"
	}
	description, err := assertSingleLineText(descInput, "provider description")
	if err != nil {
		return "", err
	}
	host, err := validateOpenShellHost(profile.Host, "provider")
	if err != nil {
		return "", err
	}
	port := profile.Port
	if port == 0 {
		port = 443
	}
	if err := validateOpenShellPort(port, "provider"); err != nil {
		return "", err
	}
	allowedIPs, err := validateOpenShellAllowedIPs(profile.AllowedIPs, "provider")
	if err != nil {
		return "", err
	}
	binaries, err := validateOpenShellBinaries(profile.Binaries, "provider profile")
	if err != nil {
		return "", err
	}

	credDesc := yamlQuote("Brokered " + profile.EnvVar + " held exclusively by OpenShell supervisor")
	lines := []string{
		"id: " + profile.ID,
		"display_name: " + yamlQuote(displayName),
		"description: " + yamlQuote(description),
		"category: " + category,
		fmt.Sprintf("inference_capable: %t", category == "inference"),
		"credentials:",
		"  - name: " + credName,
		"    description: " + credDesc,
		"    env_vars: [" + profile.EnvVar + "]",
		"    required: true",
		"    auth_style: bearer",
		"    header_name: authorization",
		"discovery:",
		"  credentials: [" + credName + "]",
		"endpoints:",
		"  - host: " + yamlHostValue(host),
		fmt.Sprintf("    port: %d", port),
		"    protocol: rest",
		"    enforcement: enforce",
	}
	if len(allowedIPs) > 0 {
		lines = append(lines, "    allowed_ips: "+yamlJSONList(allowedIPs))
	}
	if len(profile.Rules) > 0 {
		ruleLines, err := renderOpenShellRuleLines(profile.Rules, "    ")
		if err != nil {
			return "", err
		}
		lines = append(lines, ruleLines...)
	} else {
		lines = append(lines, "    access: read-only")
	}
	lines = append(lines, "binaries: "+yamlJSONList(binaries), "")
	return strings.Join(lines, "\n"), nil
}

type normalizedOpenShellConfig struct {
	Image                   string
	Workspace               string
	Mode                    string
	Scope                   string
	WorkspaceAccess         string
	Gateway                 string
	GatewayEndpoint         string
	Command                 string
	PolicyPath              string
	ManagedPolicy           bool
	Providers               []string
	ProviderProfiles        []OpenShellProviderProfile
	Policy                  *OpenShellPolicyConfig
	RemoteWorkspaceDir      string
	RemoteAgentWorkspaceDir string
	TimeoutSeconds          int
	GPU                     bool
}

func normalizeOpenShellConfig(cfg *GatewayVmOpenShellConfig) (normalizedOpenShellConfig, error) {
	if cfg == nil {
		return normalizedOpenShellConfig{}, errors.New("openshell config is nil")
	}
	if strings.TrimSpace(cfg.Backend) != OpenShellBackend {
		return normalizedOpenShellConfig{}, fmt.Errorf("unsupported openshell backend %q (expected %q)", cfg.Backend, OpenShellBackend)
	}
	img := strings.TrimSpace(cfg.Image)
	if img == "" || hasWhitespace(img) {
		return normalizedOpenShellConfig{}, errors.New("openshell image must be a non-empty image or rootfs reference")
	}
	workspaceRaw := strings.TrimSpace(cfg.Workspace)
	if workspaceRaw == "" {
		workspaceRaw = OpenShellDefaultWorkspace
	}
	workspace, err := ValidateOpenShellWorkspace(workspaceRaw)
	if err != nil {
		return normalizedOpenShellConfig{}, err
	}
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" {
		mode = OpenShellDefaultMode
	}
	if !openshellAllowedModes[mode] {
		return normalizedOpenShellConfig{}, fmt.Errorf("unsupported openshell mode %q", mode)
	}
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = OpenShellDefaultScope
	}
	if !openshellAllowedScopes[scope] {
		return normalizedOpenShellConfig{}, fmt.Errorf("unsupported openshell scope %q", scope)
	}
	workspaceAccess := strings.TrimSpace(cfg.WorkspaceAccess)
	if workspaceAccess == "" {
		workspaceAccess = OpenShellDefaultWorkspaceAccess
	}
	if !openshellAllowedWorkspaceAccess[workspaceAccess] {
		return normalizedOpenShellConfig{}, fmt.Errorf("unsupported openshell workspaceAccess %q", workspaceAccess)
	}
	remoteWorkspaceDir, err := validateOpenShellRemoteDir(cfg.RemoteWorkspaceDir, OpenShellDefaultRemoteWorkspaceDir, "remoteWorkspaceDir")
	if err != nil {
		return normalizedOpenShellConfig{}, err
	}
	remoteAgentWorkspaceDir, err := validateOpenShellRemoteDir(cfg.RemoteAgentWorkspaceDir, OpenShellDefaultRemoteAgentWorkspaceDir, "remoteAgentWorkspaceDir")
	if err != nil {
		return normalizedOpenShellConfig{}, err
	}
	timeout := cfg.TimeoutSeconds
	if timeout == 0 {
		timeout = OpenShellDefaultTimeoutSeconds
	}
	if timeout < 1 || timeout > OpenShellMaxTimeoutSeconds {
		return normalizedOpenShellConfig{}, fmt.Errorf("invalid openshell timeoutSeconds %d", cfg.TimeoutSeconds)
	}

	gateway := strings.TrimSpace(cfg.Gateway)
	if gateway != "" && hasWhitespace(gateway) {
		return normalizedOpenShellConfig{}, fmt.Errorf("invalid openshell gateway %q", cfg.Gateway)
	}
	gatewayEndpoint := strings.TrimSpace(cfg.GatewayEndpoint)
	if gatewayEndpoint != "" && hasWhitespace(gatewayEndpoint) {
		return normalizedOpenShellConfig{}, fmt.Errorf("invalid openshell gatewayEndpoint %q", cfg.GatewayEndpoint)
	}
	command := strings.TrimSpace(cfg.Command)
	if command != "" && hasControlChars(command) {
		return normalizedOpenShellConfig{}, fmt.Errorf("invalid openshell command %q", cfg.Command)
	}

	providers, err := validateOpenShellProviders(cfg.Providers)
	if err != nil {
		return normalizedOpenShellConfig{}, err
	}

	policyPath := strings.TrimSpace(cfg.PolicyPath)
	managedPolicy := policyPath == ""
	if !managedPolicy {
		if cfg.Policy != nil {
			return normalizedOpenShellConfig{}, errors.New("openshell config cannot set both policyPath and inline policy")
		}
		validatedPath, err := ValidateOpenShellPolicyPath(policyPath)
		if err != nil {
			return normalizedOpenShellConfig{}, err
		}
		policyPath = validatedPath
	} else {
		if _, err := RenderOpenShellPolicy(cfg.Policy); err != nil {
			return normalizedOpenShellConfig{}, err
		}
		policyPath = OpenShellContainerConfigDir + "/" + OpenShellPolicyFilename
	}

	seenProfiles := make(map[string]bool, len(cfg.ProviderProfiles))
	for _, profile := range cfg.ProviderProfiles {
		if seenProfiles[profile.ID] {
			return normalizedOpenShellConfig{}, fmt.Errorf("duplicate openshell provider profile id %q", profile.ID)
		}
		seenProfiles[profile.ID] = true
		if _, err := RenderOpenShellProviderProfile(profile); err != nil {
			return normalizedOpenShellConfig{}, err
		}
	}

	return normalizedOpenShellConfig{
		Image:                   img,
		Workspace:               workspace,
		Mode:                    mode,
		Scope:                   scope,
		WorkspaceAccess:         workspaceAccess,
		Gateway:                 gateway,
		GatewayEndpoint:         gatewayEndpoint,
		Command:                 command,
		PolicyPath:              policyPath,
		ManagedPolicy:           managedPolicy,
		Providers:               providers,
		ProviderProfiles:        cfg.ProviderProfiles,
		Policy:                  cfg.Policy,
		RemoteWorkspaceDir:      remoteWorkspaceDir,
		RemoteAgentWorkspaceDir: remoteAgentWorkspaceDir,
		TimeoutSeconds:          timeout,
		GPU:                     cfg.GPU,
	}, nil
}

func ValidateOpenShellConfig(cfg *GatewayVmOpenShellConfig) error {
	_, err := normalizeOpenShellConfig(cfg)
	return err
}

func BuildOpenShellOpenClawFragment(cfg *GatewayVmOpenShellConfig) (*OpenShellOpenClawFragment, error) {
	n, err := normalizeOpenShellConfig(cfg)
	if err != nil {
		return nil, err
	}
	providers := n.Providers
	if providers == nil {
		providers = []string{}
	}
	return &OpenShellOpenClawFragment{
		Agents: OpenShellAgentsSection{
			Defaults: OpenShellAgentsDefaults{
				Sandbox: OpenShellSandboxSettings{
					Mode:            "all",
					Backend:         OpenShellBackend,
					Scope:           n.Scope,
					WorkspaceAccess: n.WorkspaceAccess,
				},
			},
		},
		Plugins: OpenShellPluginsSection{
			Allow: []string{"openshell"},
			Entries: map[string]OpenShellPluginEntry{
				"openshell": {
					Enabled: true,
					Config: OpenShellPluginConfig{
						From:                    n.Image,
						Mode:                    n.Mode,
						Workspace:               n.Workspace,
						Policy:                  n.PolicyPath,
						Providers:               providers,
						AutoProviders:           false,
						RemoteWorkspaceDir:      n.RemoteWorkspaceDir,
						RemoteAgentWorkspaceDir: n.RemoteAgentWorkspaceDir,
						TimeoutSeconds:          n.TimeoutSeconds,
						Gateway:                 n.Gateway,
						GatewayEndpoint:         n.GatewayEndpoint,
						Command:                 n.Command,
						GPU:                     n.GPU,
					},
				},
			},
		},
		Tools: OpenShellToolsSection{
			Elevated: OpenShellElevatedTools{
				Enabled: false,
			},
		},
	}, nil
}

func OpenShellContainerEnv(cfg *GatewayVmOpenShellConfig) (map[string]string, error) {
	n, err := normalizeOpenShellConfig(cfg)
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		"OCTOGEE_SANDBOX_BACKEND":       OpenShellBackend,
		"OCTOGEE_OPENSHELL_POLICY_PATH": n.PolicyPath,
		"OCTOGEE_OPENSHELL_CONFIG_PATH": OpenShellContainerConfigDir + "/" + OpenShellConfigFilename,
		"OCTOGEE_OPENSHELL_WORKSPACE":   n.Workspace,
		"OCTOGEE_OPENSHELL_IMAGE":       n.Image,
	}
	if len(n.Providers) > 0 {
		env["OCTOGEE_OPENSHELL_PROVIDERS"] = strings.Join(n.Providers, ",")
	}
	if n.Gateway != "" {
		env["OCTOGEE_OPENSHELL_GATEWAY"] = n.Gateway
	}
	if n.GatewayEndpoint != "" {
		env["OCTOGEE_OPENSHELL_GATEWAY_ENDPOINT"] = n.GatewayEndpoint
	}
	if n.Command != "" {
		env["OCTOGEE_OPENSHELL_COMMAND"] = n.Command
	}
	return env, nil
}

type renderedOpenShellArtifacts struct {
	policyYAML        string
	managedPolicy     bool
	policyPath        string
	configJSON        string
	providerProfiles  map[string]string
	mountFingerprint  string
	policyFingerprint string
	fingerprint       string
}

func renderOpenShellArtifacts(cfg *GatewayVmOpenShellConfig) (renderedOpenShellArtifacts, error) {
	n, err := normalizeOpenShellConfig(cfg)
	if err != nil {
		return renderedOpenShellArtifacts{}, err
	}
	var policyYAML string
	if n.ManagedPolicy {
		policyYAML, err = RenderOpenShellPolicy(n.Policy)
		if err != nil {
			return renderedOpenShellArtifacts{}, err
		}
	}
	fragment, err := BuildOpenShellOpenClawFragment(cfg)
	if err != nil {
		return renderedOpenShellArtifacts{}, err
	}
	configBytes, err := marshalJSONIndentNoEscape(fragment)
	if err != nil {
		return renderedOpenShellArtifacts{}, err
	}
	configJSON := string(configBytes) + "\n"

	profiles := make(map[string]string, len(n.ProviderProfiles))
	for _, profile := range n.ProviderProfiles {
		rendered, err := RenderOpenShellProviderProfile(profile)
		if err != nil {
			return renderedOpenShellArtifacts{}, err
		}
		profiles[profile.ID] = rendered
	}

	var landlockMode string
	var readOnlyPaths, readWritePaths []string
	if n.Policy != nil {
		if n.Policy.LandlockMode != OpenShellHardRequirementLandlock {
			landlockMode = n.Policy.LandlockMode
		}
		readOnlyPaths = n.Policy.ReadOnlyPaths
		readWritePaths = n.Policy.ReadWritePaths
	}
	mountPayload := struct {
		PolicyPath       string            `json:"policyPath"`
		LandlockMode     string            `json:"landlockMode,omitempty"`
		ReadOnlyPaths    []string          `json:"readOnlyPaths,omitempty"`
		ReadWritePaths   []string          `json:"readWritePaths,omitempty"`
		ConfigJSON       string            `json:"configJson"`
		ProviderProfiles map[string]string `json:"providerProfiles,omitempty"`
	}{
		PolicyPath:       n.PolicyPath,
		LandlockMode:     landlockMode,
		ReadOnlyPaths:    readOnlyPaths,
		ReadWritePaths:   readWritePaths,
		ConfigJSON:       configJSON,
		ProviderProfiles: profiles,
	}
	rawMount, err := marshalJSONNoEscape(mountPayload)
	if err != nil {
		return renderedOpenShellArtifacts{}, err
	}
	mountSum := sha256.Sum256(rawMount)

	policySum := sha256.Sum256([]byte(policyYAML))

	hashPayload := struct {
		PolicyPath       string            `json:"policyPath"`
		PolicyYAML       string            `json:"policyYaml,omitempty"`
		ConfigJSON       string            `json:"configJson"`
		ProviderProfiles map[string]string `json:"providerProfiles,omitempty"`
	}{
		PolicyPath:       n.PolicyPath,
		PolicyYAML:       policyYAML,
		ConfigJSON:       configJSON,
		ProviderProfiles: profiles,
	}
	rawHash, err := marshalJSONNoEscape(hashPayload)
	if err != nil {
		return renderedOpenShellArtifacts{}, err
	}
	sum := sha256.Sum256(rawHash)

	return renderedOpenShellArtifacts{
		policyYAML:        policyYAML,
		managedPolicy:     n.ManagedPolicy,
		policyPath:        n.PolicyPath,
		configJSON:        configJSON,
		providerProfiles:  profiles,
		mountFingerprint:  hex.EncodeToString(mountSum[:])[:16],
		policyFingerprint: hex.EncodeToString(policySum[:])[:16],
		fingerprint:       hex.EncodeToString(sum[:])[:16],
	}, nil
}

// OpenShellContainerMountFingerprint hashes only container-level OpenShell
// configuration (policyContainerPath, openclaw-sandbox.json, providerProfiles)
// so changing policy.yaml rules alone does not recreate octogee-gateway.
func OpenShellContainerMountFingerprint(cfg *GatewayVmOpenShellConfig) (string, error) {
	artifacts, err := renderOpenShellArtifacts(cfg)
	if err != nil {
		return "", err
	}
	return artifacts.mountFingerprint, nil
}

func OpenShellPolicyFingerprint(cfg *GatewayVmOpenShellConfig) (string, error) {
	artifacts, err := renderOpenShellArtifacts(cfg)
	if err != nil {
		return "", err
	}
	return artifacts.policyFingerprint, nil
}

type atomicRenamer interface {
	Rename(oldPath, newPath string) error
}

func tempSuffixHex() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tmp"
	}
	return hex.EncodeToString(b[:])
}

func writeRootReadableFileIfChanged(fs AgentFs, filePath, content string) (bool, error) {
	existing, err := fs.ReadFile(filePath)
	if err != nil {
		return false, err
	}
	if existing != nil && *existing == content {
		return false, nil
	}
	if renamer, ok := fs.(atomicRenamer); ok {
		tmpPath := filePath + ".tmp." + tempSuffixHex()
		if err := fs.WriteFile(tmpPath, content, os.FileMode(0o644)); err != nil {
			return false, err
		}
		if err := fs.Chown(tmpPath, 0, 0); err != nil {
			_ = fs.Remove(tmpPath)
			return false, err
		}
		if err := fs.Chmod(tmpPath, 0o644); err != nil {
			_ = fs.Remove(tmpPath)
			return false, err
		}
		if err := renamer.Rename(tmpPath, filePath); err != nil {
			_ = fs.Remove(tmpPath)
			return false, err
		}
		return true, nil
	}
	if err := fs.WriteFile(filePath, content, 0o644); err != nil {
		return false, err
	}
	if err := fs.Chown(filePath, 0, 0); err != nil {
		return false, err
	}
	if err := fs.Chmod(filePath, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func ensureRootReadableDir(fs AgentFs, dir string) error {
	if err := fs.Mkdir(dir); err != nil {
		return err
	}
	if err := fs.Chown(dir, 0, 0); err != nil {
		return err
	}
	return fs.Chmod(dir, 0o755)
}

func MaterializeOpenShellState(fs AgentFs, stateRoot string, cfg *GatewayVmOpenShellConfig) (*MaterializedOpenShellState, error) {
	dir, err := OpenShellHostStateDir(stateRoot)
	if err != nil {
		return nil, err
	}
	artifacts, err := renderOpenShellArtifacts(cfg)
	if err != nil {
		return nil, err
	}
	if err := ensureRootReadableDir(fs, dir); err != nil {
		return nil, err
	}

	changed := false
	policyChanged := false
	policyHostPath := ""
	managedPolicyPath := dir + "/" + OpenShellPolicyFilename
	if artifacts.managedPolicy {
		policyHostPath = managedPolicyPath
		wrote, err := writeRootReadableFileIfChanged(fs, policyHostPath, artifacts.policyYAML)
		if err != nil {
			return nil, err
		}
		changed = changed || wrote
		policyChanged = wrote
	} else {
		existingPolicy, err := fs.ReadFile(managedPolicyPath)
		if err != nil {
			return nil, err
		}
		if existingPolicy != nil {
			if err := fs.Remove(managedPolicyPath); err != nil {
				return nil, err
			}
			changed = true
			policyChanged = true
		}
	}

	configHostPath := dir + "/" + OpenShellConfigFilename
	wroteConfig, err := writeRootReadableFileIfChanged(fs, configHostPath, artifacts.configJSON)
	if err != nil {
		return nil, err
	}
	changed = changed || wroteConfig

	providersDir := dir + "/" + OpenShellProvidersSubdir
	wantedProfiles := make(map[string]bool, len(artifacts.providerProfiles))
	for id := range artifacts.providerProfiles {
		wantedProfiles[id+".yaml"] = true
	}
	existingProfiles, err := fs.ReadDir(providersDir)
	if err != nil {
		return nil, err
	}
	for _, name := range existingProfiles {
		if !wantedProfiles[name] {
			if err := fs.Remove(providersDir + "/" + name); err != nil {
				return nil, err
			}
			changed = true
		}
	}

	profileHostPaths := map[string]string{}
	if len(artifacts.providerProfiles) > 0 {
		if err := ensureRootReadableDir(fs, providersDir); err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(artifacts.providerProfiles))
		for id := range artifacts.providerProfiles {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			rendered := artifacts.providerProfiles[id]
			p := providersDir + "/" + id + ".yaml"
			wrote, err := writeRootReadableFileIfChanged(fs, p, rendered)
			if err != nil {
				return nil, err
			}
			changed = changed || wrote
			profileHostPaths[id] = p
		}
	} else if len(existingProfiles) > 0 {
		if err := fs.Remove(providersDir); err != nil {
			return nil, err
		}
	}

	appliedMarkerPath := dir + "/" + OpenShellAppliedPolicyFilename
	appliedRaw, err := fs.ReadFile(appliedMarkerPath)
	if err != nil {
		return nil, err
	}
	appliedFP := ""
	if appliedRaw != nil {
		appliedFP = strings.TrimSpace(*appliedRaw)
	}
	policyReloadNeeded := artifacts.managedPolicy && artifacts.policyFingerprint != "" && appliedFP != artifacts.policyFingerprint

	// A partial reload may have changed some sandboxes. A rollback to the
	// previous policy must reapply it even when its old marker matched.
	if appliedRaw != nil && (policyReloadNeeded || !artifacts.managedPolicy || policyChanged) {
		if err := fs.Remove(appliedMarkerPath); err != nil {
			return nil, err
		}
		policyReloadNeeded = artifacts.managedPolicy
	}

	return &MaterializedOpenShellState{
		Dir:                      dir,
		PolicyHostPath:           policyHostPath,
		PolicyContainerPath:      artifacts.policyPath,
		ConfigHostPath:           configHostPath,
		ConfigContainerPath:      OpenShellContainerConfigDir + "/" + OpenShellConfigFilename,
		ProviderProfileHostPaths: profileHostPaths,
		Fingerprint:              artifacts.fingerprint,
		PolicyFingerprint:        artifacts.policyFingerprint,
		Changed:                  changed,
		PolicyChanged:            policyChanged,
		PolicyReloadNeeded:       policyReloadNeeded,
	}, nil
}

func isPullableOpenShellImage(imageRef string) bool {
	if !immutableImageRefRe.MatchString(imageRef) {
		return false
	}
	parts := strings.Split(imageRef, "/")
	first := parts[0]
	return len(parts) > 1 && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost")
}

func EvaluateSandboxEnvHygiene(envOutput string, brokeredEnvVars []string) OpenShellEnvHygieneResult {
	vars := make(map[string]string)
	for _, rawLine := range strings.Split(envOutput, "\n") {
		line := strings.TrimSpace(rawLine)
		if sep := strings.IndexByte(line, '='); sep > 0 {
			vars[line[:sep]] = line[sep+1:]
		}
	}

	var findings []string
	for _, key := range openshellForbiddenSandboxEnvKeys {
		if vars[key] != "" {
			findings = append(findings, fmt.Sprintf("forbidden secret %s is present in sandbox environment", key))
		}
	}
	for _, brokerKey := range brokeredEnvVars {
		if value := vars[brokerKey]; value != "" && !strings.HasPrefix(value, "openshell:resolve:") {
			findings = append(findings, fmt.Sprintf("brokered variable %s holds a raw value instead of an openshell:resolve: placeholder", brokerKey))
		}
	}

	return OpenShellEnvHygieneResult{
		OK:       len(findings) == 0,
		Findings: findings,
	}
}

func openshellDirExists(fs AgentFs, dir string) (bool, error) {
	entries, err := fs.ReadDir(dir)
	if err != nil {
		return false, err
	}
	if len(entries) > 0 {
		return true, nil
	}
	parentEntries, err := fs.ReadDir(path.Dir(dir))
	if err != nil {
		return false, err
	}
	base := path.Base(dir)
	for _, entry := range parentEntries {
		if entry == base {
			return true, nil
		}
	}
	return false, nil
}

// WithdrawOpenShellState evicts any containers placed in octosandboxes.slice
// and removes materialized <StateRoot>/openshell artifacts after the gateway
// container has been converged without OpenShell mounts. If eviction fails,
// <StateRoot>/openshell is left intact as a durable retry marker. Host client
// credentials under /var/lib/octogee/openshell/{client,tls,known_hosts} are
// never touched.
func WithdrawOpenShellState(ctx context.Context, deps *VmAgentDeps, bundle *GatewayVmRuntimeBundle) error {
	if bundle != nil && bundle.OpenShell != nil {
		return nil
	}
	openshellDir, err := OpenShellHostStateDir(deps.StateRoot)
	if err != nil {
		return err
	}
	exists, err := openshellDirExists(deps.Fs, openshellDir)
	if err != nil {
		return err
	}
	// A controller-requested withdrawal also checks for orphaned sandboxes
	// after a restart or loss of the on-disk marker.
	if !exists && (bundle == nil || !bundle.OpenShellWithdrawal) {
		return nil
	}

	protected := map[string]bool{
		AgentContainer:     true,
		HostProbeContainer: true,
	}
	if bundle != nil {
		if bundle.Init != nil && bundle.Init.Name != "" {
			protected[ContainerName(bundle.Init.Name)] = true
		}
		for _, c := range bundle.Containers {
			if c.Name != "" {
				protected[ContainerName(c.Name)] = true
			}
		}
	}

	containers, err := ListContainers(ctx, deps.Engine, true)
	if err != nil {
		return fmt.Errorf("withdraw OpenShell state: %w", err)
	}

	var evicted int
	var evictErrs []error
	for _, summary := range containers {
		skip := protected[summary.ID]
		if !skip {
			for _, rawName := range summary.Names {
				name := strings.TrimPrefix(rawName, "/")
				if protected[name] {
					skip = true
					break
				}
			}
		}
		if skip {
			continue
		}
		target := summary.ID
		if target == "" && len(summary.Names) > 0 {
			target = strings.TrimPrefix(summary.Names[0], "/")
		}
		if target == "" {
			continue
		}
		insp, err := InspectContainer(ctx, deps.Engine, target)
		if err != nil {
			evictErrs = append(evictErrs, fmt.Errorf("inspect %s: %w", target, err))
			continue
		}
		if insp == nil || insp.HostConfig == nil || insp.HostConfig.CgroupParent != OpenShellSandboxCgroupParent {
			continue
		}
		if err := RemoveContainerWithOptions(ctx, deps.Engine, target, true); err != nil {
			evictErrs = append(evictErrs, fmt.Errorf("remove sandbox %s: %w", target, err))
			continue
		}
		evicted++
	}
	if err := errors.Join(evictErrs...); err != nil {
		return fmt.Errorf("withdraw OpenShell state: %w", err)
	}
	if !exists && evicted == 0 {
		return nil
	}
	if err := deps.Fs.RemoveAll(openshellDir); err != nil {
		return fmt.Errorf("withdraw OpenShell state: remove %s: %w", openshellDir, err)
	}
	deps.Log(fmt.Sprintf("[vm-agent] withdrew OpenShell sandbox config from %s (evicted %d sandbox container(s))", openshellDir, evicted))
	return nil
}

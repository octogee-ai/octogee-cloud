package helm

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	OpenShellBackend                        = "openshell"
	OpenShellLocalGateway                   = "openshell"
	OpenShellLocalEndpoint                  = "https://127.0.0.1:17670"
	OpenShellDefaultWorkspace               = "octogee"
	OpenShellDefaultMode                    = "mirror"
	OpenShellDefaultScope                   = "session"
	OpenShellDefaultWorkspaceAccess         = "rw"
	OpenShellDefaultRemoteWorkspaceDir      = "/sandbox/workspace"
	OpenShellDefaultRemoteAgentWorkspaceDir = "/sandbox/agent"
	OpenShellDefaultTimeoutSeconds          = 180
	OpenShellMaxTimeoutSeconds              = 2147000
	OpenShellHardRequirementLandlock        = "hard_requirement"
	OpenShellApprovalModeRestricted         = "restricted"
	OpenShellApprovalModeAlwaysAllow        = "always-allow"
)

var (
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
	openshellAllowedApprovalModes = map[string]bool{
		OpenShellApprovalModeRestricted:  true,
		OpenShellApprovalModeAlwaysAllow: true,
	}
	openshellAllowedApprovedRuleScopes = map[string]bool{
		"session": true,
		"gateway": true,
	}
	openshellAllowedBinaryPrefixes = []string{
		"/usr/local/bin/",
		"/usr/bin/",
		"/bin/",
		"/usr/local/go/bin/",
	}
	openshellForbiddenShellBinaries = map[string]bool{
		"sh":      true,
		"bash":    true,
		"dash":    true,
		"zsh":     true,
		"ksh":     true,
		"ash":     true,
		"csh":     true,
		"tcsh":    true,
		"fish":    true,
		"busybox": true,
		"env":     true,
		"nohup":   true,
		"nice":    true,
		"stdbuf":  true,
		"timeout": true,
		"xargs":   true,
		"find":    true,
		"su":      true,
		"sudo":    true,
		"chroot":  true,
		"setsid":  true,
		"script":  true,
		"expect":  true,
	}

	openshellIPv4LinkLocalPrefix = netip.MustParsePrefix("169.254.0.0/16")
	openshellIPv6LinkLocalPrefix = netip.MustParsePrefix("fe80::/10")
	openshellPrivateIPPrefixes   = []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("ff00::/8"),
	}

	openshellForbiddenMetadataHosts = map[string]bool{
		"metadata":                 true,
		"metadata.goog":            true,
		"metadata.google.internal": true,
	}
	openshellRuleKeySanitizeRe = regexp.MustCompile(`[^a-z0-9_]+`)
	openshellRuleKeyPrefixMax  = 32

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
)

// OpenShellHTTPRule mirrors vm-gateway-agent's OpenShellHTTPRule JSON wire schema.
type OpenShellHTTPRule struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// OpenShellNetworkPolicy mirrors vm-gateway-agent's OpenShellNetworkPolicy JSON wire schema.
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

// OpenShellPolicyConfig mirrors vm-gateway-agent's OpenShellPolicyConfig JSON wire schema.
type OpenShellPolicyConfig struct {
	LandlockMode    string                   `json:"landlockMode,omitempty"`
	ReadOnlyPaths   []string                 `json:"readOnlyPaths,omitempty"`
	ReadWritePaths  []string                 `json:"readWritePaths,omitempty"`
	NetworkPolicies []OpenShellNetworkPolicy `json:"networkPolicies,omitempty"`
}

// OpenShellProviderProfile mirrors vm-gateway-agent's OpenShellProviderProfile JSON wire schema.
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

// OpenShellApprovedRule represents an owner-approved (or YOLO auto-approved)
// outbound egress rule enforced through OpenShell policy.networkPolicies.
type OpenShellApprovedRule struct {
	ID           string   `json:"id"`
	Scope        string   `json:"scope"`
	Host         string   `json:"host"`
	Port         int      `json:"port"`
	Protocol     string   `json:"protocol,omitempty"`
	Methods      []string `json:"methods"`
	Path         string   `json:"path"`
	Binaries     []string `json:"binaries"`
	ExpiresAtMs  int64    `json:"expiresAtMs,omitempty"`
	ApprovedAtMs int64    `json:"approvedAtMs,omitempty"`
}

// OpenShellConfig mirrors vm-gateway-agent's GatewayVmOpenShellConfig JSON wire schema.
type OpenShellConfig struct {
	Enabled                 *bool                      `json:"enabled,omitempty"`
	ApprovalMode            string                     `json:"approvalMode,omitempty"`
	ApprovedRules           []OpenShellApprovedRule    `json:"approvedRules,omitempty"`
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

func openshellHasControlChars(s string) bool {
	return strings.ContainsAny(s, "\r\n\x00")
}

func openshellHasWhitespace(s string) bool {
	return strings.ContainsAny(s, " \t\r\n\v\f\x00")
}

func openshellAssertSingleLineText(value, label string) (string, error) {
	text := strings.TrimSpace(value)
	if text == "" || openshellHasControlChars(text) {
		return "", fmt.Errorf("%s must be non-empty single-line text without control characters", label)
	}
	return text, nil
}

func openshellAssertAbsolutePath(value, label string) (string, error) {
	if value == "" || !strings.HasPrefix(value, "/") || openshellHasControlChars(value) {
		return "", fmt.Errorf("%s must be a single-line absolute path", label)
	}
	for _, seg := range strings.Split(value, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%s must not contain parent directory traversal", label)
		}
	}
	return value, nil
}

func openshellPathsOverlap(a, b string) bool {
	if a == b || a == "/" || b == "/" {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// ValidateOpenShellWorkspace checks that an OpenShell workspace name conforms
// to the 1-19 char lowercase alphanumeric and single-hyphen contract.
func ValidateOpenShellWorkspace(name string) (string, error) {
	if !openshellWorkspaceRe.MatchString(name) || strings.Contains(name, "--") {
		return "", fmt.Errorf("invalid OpenShell workspace %q: use 1-19 lowercase letters, digits, or single hyphens", name)
	}
	return name, nil
}

// ValidateOpenShellPolicyPath validates an absolute policy file path and
// rejects hidden dot-directory/dot-file segments incompatible with snap confinement.
func ValidateOpenShellPolicyPath(p string) (string, error) {
	trimmed := strings.TrimSpace(p)
	checked, err := openshellAssertAbsolutePath(trimmed, "openshell policy path")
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

func validateOpenShellProviders(providers []string) ([]string, error) {
	if len(providers) == 0 {
		return nil, nil
	}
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
	if len(unique) == 0 {
		return nil, nil
	}
	return unique, nil
}

func validateOpenShellRemoteDir(dir, label string) (string, error) {
	val := strings.TrimSpace(dir)
	if val == "" {
		return "", nil
	}
	checked, err := openshellAssertAbsolutePath(val, label)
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

func validateOpenShellPort(port int, label string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("invalid %s port: %d", label, port)
	}
	return nil
}

func validateOpenShellHost(host, label string) (string, error) {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" || openshellHasWhitespace(trimmed) {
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
		if entry == "" || openshellHasWhitespace(entry) {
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
		checked, err := openshellAssertAbsolutePath(bin, "binary in "+label)
		if err != nil {
			return nil, err
		}
		if openshellHasWhitespace(checked) || strings.ContainsAny(checked, "[]{},#\"'") {
			return nil, fmt.Errorf("invalid binary path %q in %s", bin, label)
		}
		out = append(out, checked)
	}
	return out, nil
}

func validateOpenShellHTTPRules(rules []OpenShellHTTPRule) ([]OpenShellHTTPRule, error) {
	if len(rules) == 0 {
		return nil, nil
	}
	out := make([]OpenShellHTTPRule, 0, len(rules))
	for _, rule := range rules {
		method := strings.ToUpper(strings.TrimSpace(rule.Method))
		rulePath := rule.Path
		if !openshellAllowedHTTPMethods[method] || !strings.HasPrefix(rulePath, "/") || strings.ContainsAny(rulePath, "\r\n\x00\"'") {
			return nil, fmt.Errorf("invalid L7 HTTP rule: method=%q path=%q", rule.Method, rule.Path)
		}
		out = append(out, OpenShellHTTPRule{Method: method, Path: rulePath})
	}
	return out, nil
}

func validateOpenShellFilesystemPath(p, label string, writable bool) (string, error) {
	if strings.TrimSpace(p) != p || strings.Contains(p, "#") {
		return "", fmt.Errorf("invalid %s %q: must not contain leading/trailing whitespace or YAML comment characters (#)", label, p)
	}
	checked, err := openshellAssertAbsolutePath(p, label)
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
		if openshellPathsOverlap(cleaned, forbidden) {
			return "", fmt.Errorf("forbidden %s %q: overlaps restricted host path %q", label, p, forbidden)
		}
	}
	for _, forbidden := range openshellForbiddenExactOrChildPaths {
		if cleaned == forbidden || strings.HasPrefix(cleaned, forbidden+"/") {
			return "", fmt.Errorf("forbidden %s %q: host secret path must not be exposed inside sandbox", label, p)
		}
	}
	if writable && openshellPathsOverlap(cleaned, "/etc") {
		return "", fmt.Errorf("forbidden %s %q: /etc must not be writable inside sandbox", label, p)
	}
	if strings.HasSuffix(cleaned, "/tokens") || strings.Contains(cleaned, "/tokens/") {
		return "", fmt.Errorf("forbidden %s %q: projected token directory must not be exposed inside sandbox", label, p)
	}
	return cleaned, nil
}

func normalizeOpenShellPolicy(policy *OpenShellPolicyConfig) (*OpenShellPolicyConfig, error) {
	if policy == nil {
		return nil, nil
	}
	landlockMode := strings.TrimSpace(policy.LandlockMode)
	if landlockMode != "" && landlockMode != OpenShellHardRequirementLandlock {
		return nil, fmt.Errorf("unsupported landlockMode %q: dedicated VM sandboxes require %q", landlockMode, OpenShellHardRequirementLandlock)
	}

	var ro []string
	if len(policy.ReadOnlyPaths) > 0 {
		ro = make([]string, 0, len(policy.ReadOnlyPaths))
		for _, p := range policy.ReadOnlyPaths {
			checked, err := validateOpenShellFilesystemPath(p, "readOnlyPath", false)
			if err != nil {
				return nil, err
			}
			ro = append(ro, checked)
		}
	}
	var rw []string
	if len(policy.ReadWritePaths) > 0 {
		rw = make([]string, 0, len(policy.ReadWritePaths))
		for _, p := range policy.ReadWritePaths {
			checked, err := validateOpenShellFilesystemPath(p, "readWritePath", true)
			if err != nil {
				return nil, err
			}
			rw = append(rw, checked)
		}
	}

	var networkPolicies []OpenShellNetworkPolicy
	if len(policy.NetworkPolicies) > 0 {
		seenKeys := make(map[string]bool, len(policy.NetworkPolicies))
		networkPolicies = make([]OpenShellNetworkPolicy, 0, len(policy.NetworkPolicies))
		for _, np := range policy.NetworkPolicies {
			key := strings.TrimSpace(np.Key)
			if !openshellPolicyKeyRe.MatchString(key) {
				return nil, fmt.Errorf("invalid network policy key %q", np.Key)
			}
			if seenKeys[key] {
				return nil, fmt.Errorf("duplicate network policy key %q", key)
			}
			seenKeys[key] = true
			host, err := validateOpenShellHost(np.Host, key)
			if err != nil {
				return nil, err
			}
			if err := validateOpenShellPort(np.Port, key); err != nil {
				return nil, err
			}
			binaries, err := validateOpenShellBinaries(np.Binaries, fmt.Sprintf("network policy %q", key))
			if err != nil {
				return nil, err
			}
			name := ""
			if strings.TrimSpace(np.Name) != "" {
				name, err = openshellAssertSingleLineText(np.Name, fmt.Sprintf("network policy name (%s)", key))
				if err != nil {
					return nil, err
				}
			}
			protocol := strings.TrimSpace(np.Protocol)
			if protocol != "" && !openshellAllowedProtocols[protocol] {
				return nil, fmt.Errorf("unsupported protocol %q", protocol)
			}
			allowedIPs, err := validateOpenShellAllowedIPs(np.AllowedIPs, key)
			if err != nil {
				return nil, err
			}
			rules, err := validateOpenShellHTTPRules(np.Rules)
			if err != nil {
				return nil, err
			}
			access := strings.TrimSpace(np.Access)
			if len(rules) == 0 && access != "" && !openshellAllowedAccess[access] {
				return nil, fmt.Errorf("unsupported endpoint access %q", access)
			}
			networkPolicies = append(networkPolicies, OpenShellNetworkPolicy{
				Key:        key,
				Name:       name,
				Host:       host,
				Port:       np.Port,
				Protocol:   protocol,
				Access:     access,
				AllowedIPs: allowedIPs,
				Rules:      rules,
				Binaries:   binaries,
			})
		}
	}

	return &OpenShellPolicyConfig{
		LandlockMode:    landlockMode,
		ReadOnlyPaths:   ro,
		ReadWritePaths:  rw,
		NetworkPolicies: networkPolicies,
	}, nil
}

func normalizeOpenShellProviderProfiles(profiles []OpenShellProviderProfile) ([]OpenShellProviderProfile, error) {
	if len(profiles) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(profiles))
	out := make([]OpenShellProviderProfile, 0, len(profiles))
	for _, profile := range profiles {
		if !openshellProviderNameRe.MatchString(profile.ID) {
			return nil, fmt.Errorf("invalid provider profile id %q", profile.ID)
		}
		if seen[profile.ID] {
			return nil, fmt.Errorf("duplicate openshell provider profile id %q", profile.ID)
		}
		seen[profile.ID] = true

		category := strings.TrimSpace(profile.Category)
		if category != "" && !openshellAllowedCategories[category] {
			return nil, fmt.Errorf("unsupported provider profile category %q", category)
		}
		credName := strings.TrimSpace(profile.CredentialName)
		if credName != "" && !openshellCredentialNameRe.MatchString(credName) {
			return nil, fmt.Errorf("invalid provider credentialName %q", credName)
		}
		if !openshellEnvVarRe.MatchString(profile.EnvVar) {
			return nil, fmt.Errorf("invalid provider credential envVar %q", profile.EnvVar)
		}
		displayName := ""
		if strings.TrimSpace(profile.DisplayName) != "" {
			var err error
			displayName, err = openshellAssertSingleLineText(profile.DisplayName, "provider displayName")
			if err != nil {
				return nil, err
			}
		}
		description := ""
		if strings.TrimSpace(profile.Description) != "" {
			var err error
			description, err = openshellAssertSingleLineText(profile.Description, "provider description")
			if err != nil {
				return nil, err
			}
		}
		host, err := validateOpenShellHost(profile.Host, "provider")
		if err != nil {
			return nil, err
		}
		if profile.Port != 0 {
			if err := validateOpenShellPort(profile.Port, "provider"); err != nil {
				return nil, err
			}
		}
		allowedIPs, err := validateOpenShellAllowedIPs(profile.AllowedIPs, "provider")
		if err != nil {
			return nil, err
		}
		rules, err := validateOpenShellHTTPRules(profile.Rules)
		if err != nil {
			return nil, err
		}
		binaries, err := validateOpenShellBinaries(profile.Binaries, "provider profile")
		if err != nil {
			return nil, err
		}
		out = append(out, OpenShellProviderProfile{
			ID:             profile.ID,
			DisplayName:    displayName,
			Description:    description,
			Category:       category,
			CredentialName: credName,
			EnvVar:         profile.EnvVar,
			Host:           host,
			Port:           profile.Port,
			AllowedIPs:     allowedIPs,
			Rules:          rules,
			Binaries:       binaries,
		})
	}
	return out, nil
}

// SanitizeOpenShellRuleKey converts an approval or rule identifier into a
// deterministic, collision-resistant OpenShell network_policies map key
// prefixed with "approved_".
func SanitizeOpenShellRuleKey(id string) string {
	trimmed := strings.TrimSpace(id)
	sanitized := openshellRuleKeySanitizeRe.ReplaceAllString(strings.ToLower(trimmed), "_")
	sanitized = strings.Trim(sanitized, "_")
	if len(sanitized) > openshellRuleKeyPrefixMax {
		sanitized = strings.TrimRight(sanitized[:openshellRuleKeyPrefixMax], "_")
	}
	if sanitized == "" {
		sanitized = "rule"
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "approved_" + sanitized + "_" + hex.EncodeToString(sum[:])[:10]
}

// SameOpenShellApprovedRuleSpec reports whether two approved rules match on
// their effective egress policy specification (ignoring ID and timestamps).
func SameOpenShellApprovedRuleSpec(a, b OpenShellApprovedRule) bool {
	if a.Scope != b.Scope ||
		a.Host != b.Host ||
		a.Port != b.Port ||
		a.Protocol != b.Protocol ||
		a.Path != b.Path {
		return false
	}
	if len(a.Methods) != len(b.Methods) || len(a.Binaries) != len(b.Binaries) {
		return false
	}
	am := append([]string(nil), a.Methods...)
	bm := append([]string(nil), b.Methods...)
	sort.Strings(am)
	sort.Strings(bm)
	for i := range am {
		if am[i] != bm[i] {
			return false
		}
	}
	ab := append([]string(nil), a.Binaries...)
	bb := append([]string(nil), b.Binaries...)
	sort.Strings(ab)
	sort.Strings(bb)
	for i := range ab {
		if ab[i] != bb[i] {
			return false
		}
	}
	return true
}

func validateOpenShellApprovedRuleHost(host string) (string, error) {
	checked, err := validateOpenShellHost(host, "approved rule")
	if err != nil {
		if strings.HasPrefix(err.Error(), "forbidden ") {
			return "", fmt.Errorf("approvalBypassDenied: %w", err)
		}
		return "", err
	}
	lower := strings.TrimSuffix(strings.ToLower(checked), ".")
	if lower == "localhost" ||
		strings.HasSuffix(lower, ".localhost") ||
		lower == "host.openshell.internal" ||
		strings.HasSuffix(lower, ".internal") {
		return "", fmt.Errorf("approvalBypassDenied: forbidden approved rule host %q: internal and loopback hosts are denied", host)
	}
	if addr, err := netip.ParseAddr(lower); err == nil {
		unmapped := addr.Unmap()
		if unmapped.IsLoopback() || unmapped.IsUnspecified() {
			return "", fmt.Errorf("approvalBypassDenied: forbidden approved rule IP %q: loopback and unspecified addresses are denied", host)
		}
		for _, prefix := range openshellPrivateIPPrefixes {
			if prefix.Contains(unmapped) {
				return "", fmt.Errorf("approvalBypassDenied: forbidden approved rule IP %q: overlaps restricted CIDR %s", host, prefix.String())
			}
		}
	}
	return checked, nil
}

func validateOpenShellApprovedRuleBinaries(binaries []string) ([]string, error) {
	if len(binaries) == 0 {
		return nil, errors.New("approvalBypassDenied: approved rule must declare at least one binary path")
	}
	seen := make(map[string]bool, len(binaries))
	out := make([]string, 0, len(binaries))
	for _, raw := range binaries {
		checked, err := openshellAssertAbsolutePath(raw, "approved rule binary")
		if err != nil {
			return nil, fmt.Errorf("approvalBypassDenied: %w", err)
		}
		if openshellHasWhitespace(checked) || strings.ContainsAny(checked, "[]{},#\"'") {
			return nil, fmt.Errorf("approvalBypassDenied: invalid binary path %q", raw)
		}
		cleaned := path.Clean(checked)
		if cleaned != checked {
			return nil, fmt.Errorf("approvalBypassDenied: binary path %q must be clean without redundant segments", raw)
		}
		allowedPrefix := ""
		for _, prefix := range openshellAllowedBinaryPrefixes {
			if strings.HasPrefix(cleaned, prefix) && len(cleaned) > len(prefix) {
				allowedPrefix = prefix
				break
			}
		}
		if allowedPrefix == "" {
			return nil, fmt.Errorf("approvalBypassDenied: binary %q must be under /usr/local/bin/, /usr/bin/, /bin/, or /usr/local/go/bin/", raw)
		}
		rest := strings.TrimPrefix(cleaned, allowedPrefix)
		if strings.Contains(rest, "/") {
			return nil, fmt.Errorf("approvalBypassDenied: binary %q must reference a direct executable name", raw)
		}
		if openshellForbiddenShellBinaries[strings.ToLower(rest)] {
			return nil, fmt.Errorf("approvalBypassDenied: shell or generic launcher binary %q is not allowed in egress rules", raw)
		}
		if !seen[cleaned] {
			seen[cleaned] = true
			out = append(out, cleaned)
		}
	}
	return out, nil
}

// ValidateOpenShellApprovedRule enforces the non-overridable Hard Ceiling (PT-8)
// on an approved outbound egress rule.
func ValidateOpenShellApprovedRule(rule OpenShellApprovedRule) (OpenShellApprovedRule, error) {
	id, err := openshellAssertSingleLineText(rule.ID, "approved rule id")
	if err != nil {
		return OpenShellApprovedRule{}, err
	}
	scope := strings.TrimSpace(rule.Scope)
	if !openshellAllowedApprovedRuleScopes[scope] {
		return OpenShellApprovedRule{}, fmt.Errorf("unsupported approved rule scope %q (expected session or gateway)", rule.Scope)
	}
	if scope == "session" && rule.ExpiresAtMs <= 0 {
		return OpenShellApprovedRule{}, errors.New("session-scoped approved rule requires expiresAtMs > 0")
	}
	if scope == "gateway" && rule.ExpiresAtMs != 0 {
		return OpenShellApprovedRule{}, errors.New("gateway-scoped approved rule must have expiresAtMs == 0")
	}
	host, err := validateOpenShellApprovedRuleHost(rule.Host)
	if err != nil {
		return OpenShellApprovedRule{}, err
	}
	if err := validateOpenShellPort(rule.Port, "approved rule"); err != nil {
		return OpenShellApprovedRule{}, err
	}
	protocol := strings.TrimSpace(rule.Protocol)
	if protocol == "" {
		protocol = "rest"
	}
	if !openshellAllowedProtocols[protocol] {
		return OpenShellApprovedRule{}, fmt.Errorf("unsupported approved rule protocol %q", rule.Protocol)
	}
	if len(rule.Methods) == 0 {
		return OpenShellApprovedRule{}, errors.New("approved rule must declare at least one HTTP method")
	}
	seenMethods := make(map[string]bool, len(rule.Methods))
	methods := make([]string, 0, len(rule.Methods))
	for _, rawMethod := range rule.Methods {
		method := strings.ToUpper(strings.TrimSpace(rawMethod))
		if !openshellAllowedHTTPMethods[method] {
			return OpenShellApprovedRule{}, fmt.Errorf("unsupported approved rule HTTP method %q", rawMethod)
		}
		if !seenMethods[method] {
			seenMethods[method] = true
			methods = append(methods, method)
		}
	}
	rulePath := strings.TrimSpace(rule.Path)
	if rulePath == "" || !strings.HasPrefix(rulePath, "/") || strings.ContainsAny(rulePath, "\r\n\x00\"'") {
		return OpenShellApprovedRule{}, fmt.Errorf("invalid approved rule path %q", rule.Path)
	}
	binaries, err := validateOpenShellApprovedRuleBinaries(rule.Binaries)
	if err != nil {
		return OpenShellApprovedRule{}, err
	}
	return OpenShellApprovedRule{
		ID:           id,
		Scope:        scope,
		Host:         host,
		Port:         rule.Port,
		Protocol:     protocol,
		Methods:      methods,
		Path:         rulePath,
		Binaries:     binaries,
		ExpiresAtMs:  rule.ExpiresAtMs,
		ApprovedAtMs: rule.ApprovedAtMs,
	}, nil
}

func mergeApprovedRulesIntoPolicy(policy *OpenShellPolicyConfig, approved []OpenShellApprovedRule) *OpenShellPolicyConfig {
	if len(approved) == 0 {
		return policy
	}
	out := &OpenShellPolicyConfig{}
	seenKeys := make(map[string]bool)
	if policy != nil {
		out.LandlockMode = policy.LandlockMode
		if len(policy.ReadOnlyPaths) > 0 {
			out.ReadOnlyPaths = append([]string(nil), policy.ReadOnlyPaths...)
		}
		if len(policy.ReadWritePaths) > 0 {
			out.ReadWritePaths = append([]string(nil), policy.ReadWritePaths...)
		}
		for _, np := range policy.NetworkPolicies {
			seenKeys[np.Key] = true
			out.NetworkPolicies = append(out.NetworkPolicies, np)
		}
	}
	converted := make([]OpenShellNetworkPolicy, 0, len(approved))
	for _, rule := range approved {
		key := SanitizeOpenShellRuleKey(rule.ID)
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		httpRules := make([]OpenShellHTTPRule, 0, len(rule.Methods))
		for _, method := range rule.Methods {
			httpRules = append(httpRules, OpenShellHTTPRule{Method: method, Path: rule.Path})
		}
		protocol := rule.Protocol
		if protocol == "" {
			protocol = "rest"
		}
		converted = append(converted, OpenShellNetworkPolicy{
			Key:      key,
			Name:     "Approved " + rule.Host,
			Host:     rule.Host,
			Port:     rule.Port,
			Protocol: protocol,
			Rules:    httpRules,
			Binaries: append([]string(nil), rule.Binaries...),
		})
	}
	sort.Slice(converted, func(i, j int) bool {
		return converted[i].Key < converted[j].Key
	})
	out.NetworkPolicies = append(out.NetworkPolicies, converted...)
	return out
}

// NormalizeOpenShellConfig validates and returns a normalized copy of cfg
// conforming to vm-gateway-agent's GatewayVmOpenShellConfig wire contract.
func NormalizeOpenShellConfig(cfg *OpenShellConfig) (*OpenShellConfig, error) {
	return NormalizeOpenShellConfigAt(cfg, time.Now().UnixMilli())
}

// NormalizeOpenShellConfigAt validates cfg, prunes expired session-scoped
// ApprovedRules relative to nowMs, and merges active ApprovedRules into
// Policy.NetworkPolicies when inline policy mode is active.
func NormalizeOpenShellConfigAt(cfg *OpenShellConfig, nowMs int64) (*OpenShellConfig, error) {
	if cfg == nil {
		return nil, errors.New("openshell config is nil")
	}
	var enabled *bool
	if cfg.Enabled != nil {
		v := *cfg.Enabled
		enabled = &v
	}
	approvalMode := strings.TrimSpace(cfg.ApprovalMode)
	if approvalMode != "" && !openshellAllowedApprovalModes[approvalMode] {
		return nil, fmt.Errorf("unsupported openshell approvalMode %q", cfg.ApprovalMode)
	}
	backend := strings.TrimSpace(cfg.Backend)
	if backend == "" {
		backend = OpenShellBackend
	}
	if backend != OpenShellBackend {
		return nil, fmt.Errorf("unsupported openshell backend %q (expected %q)", cfg.Backend, OpenShellBackend)
	}
	img := strings.TrimSpace(cfg.Image)
	if img == "" || openshellHasWhitespace(img) {
		return nil, errors.New("openshell image must be a non-empty image or rootfs reference")
	}
	workspaceRaw := strings.TrimSpace(cfg.Workspace)
	if workspaceRaw == "" {
		workspaceRaw = OpenShellDefaultWorkspace
	}
	workspace, err := ValidateOpenShellWorkspace(workspaceRaw)
	if err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(cfg.Mode)
	if mode == "" {
		mode = OpenShellDefaultMode
	}
	if !openshellAllowedModes[mode] {
		return nil, fmt.Errorf("unsupported openshell mode %q", mode)
	}
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = OpenShellDefaultScope
	}
	if !openshellAllowedScopes[scope] {
		return nil, fmt.Errorf("unsupported openshell scope %q", scope)
	}
	workspaceAccess := strings.TrimSpace(cfg.WorkspaceAccess)
	if workspaceAccess == "" {
		workspaceAccess = OpenShellDefaultWorkspaceAccess
	}
	if !openshellAllowedWorkspaceAccess[workspaceAccess] {
		return nil, fmt.Errorf("unsupported openshell workspaceAccess %q", workspaceAccess)
	}
	remoteWorkspaceDir, err := validateOpenShellRemoteDir(cfg.RemoteWorkspaceDir, "remoteWorkspaceDir")
	if err != nil {
		return nil, err
	}
	remoteAgentWorkspaceDir, err := validateOpenShellRemoteDir(cfg.RemoteAgentWorkspaceDir, "remoteAgentWorkspaceDir")
	if err != nil {
		return nil, err
	}
	if cfg.TimeoutSeconds < 0 || cfg.TimeoutSeconds > OpenShellMaxTimeoutSeconds {
		return nil, fmt.Errorf("invalid openshell timeoutSeconds %d", cfg.TimeoutSeconds)
	}
	gateway := strings.TrimSpace(cfg.Gateway)
	if gateway != "" && openshellHasWhitespace(gateway) {
		return nil, fmt.Errorf("invalid openshell gateway %q", cfg.Gateway)
	}
	gatewayEndpoint := strings.TrimSpace(cfg.GatewayEndpoint)
	if gatewayEndpoint != "" && openshellHasWhitespace(gatewayEndpoint) {
		return nil, fmt.Errorf("invalid openshell gatewayEndpoint %q", cfg.GatewayEndpoint)
	}
	command := strings.TrimSpace(cfg.Command)
	if command != "" && openshellHasControlChars(command) {
		return nil, fmt.Errorf("invalid openshell command %q", cfg.Command)
	}
	providers, err := validateOpenShellProviders(cfg.Providers)
	if err != nil {
		return nil, err
	}

	var activeRules []OpenShellApprovedRule
	if len(cfg.ApprovedRules) > 0 {
		seenByID := make(map[string]OpenShellApprovedRule, len(cfg.ApprovedRules))
		for _, rawRule := range cfg.ApprovedRules {
			if rawRule.Scope == "session" && rawRule.ExpiresAtMs > 0 && rawRule.ExpiresAtMs <= nowMs {
				continue
			}
			checked, err := ValidateOpenShellApprovedRule(rawRule)
			if err != nil {
				return nil, err
			}
			if prev, exists := seenByID[checked.ID]; exists {
				if !SameOpenShellApprovedRuleSpec(prev, checked) {
					return nil, fmt.Errorf("duplicate approved rule id %q with conflicting specification", checked.ID)
				}
				continue
			}
			seenByID[checked.ID] = checked
			activeRules = append(activeRules, checked)
		}
	}

	policyPath := strings.TrimSpace(cfg.PolicyPath)
	var normalizedPolicy *OpenShellPolicyConfig
	if policyPath != "" {
		if cfg.Policy != nil {
			return nil, errors.New("openshell config cannot set both policyPath and inline policy")
		}
		policyPath, err = ValidateOpenShellPolicyPath(policyPath)
		if err != nil {
			return nil, err
		}
	} else if cfg.Policy != nil {
		normalizedPolicy, err = normalizeOpenShellPolicy(cfg.Policy)
		if err != nil {
			return nil, err
		}
	}
	if policyPath == "" && len(activeRules) > 0 {
		normalizedPolicy = mergeApprovedRulesIntoPolicy(normalizedPolicy, activeRules)
	}

	profiles, err := normalizeOpenShellProviderProfiles(cfg.ProviderProfiles)
	if err != nil {
		return nil, err
	}

	return &OpenShellConfig{
		Enabled:                 enabled,
		ApprovalMode:            approvalMode,
		ApprovedRules:           activeRules,
		Backend:                 backend,
		Image:                   img,
		Workspace:               workspace,
		Mode:                    mode,
		Scope:                   scope,
		WorkspaceAccess:         workspaceAccess,
		Gateway:                 gateway,
		GatewayEndpoint:         gatewayEndpoint,
		Command:                 command,
		PolicyPath:              policyPath,
		Providers:               providers,
		ProviderProfiles:        profiles,
		Policy:                  normalizedPolicy,
		RemoteWorkspaceDir:      remoteWorkspaceDir,
		RemoteAgentWorkspaceDir: remoteAgentWorkspaceDir,
		TimeoutSeconds:          cfg.TimeoutSeconds,
		GPU:                     cfg.GPU,
	}, nil
}

// DecodeOpenShellConfigJSON strictly decodes a JSON object into an OpenShellConfig
// without normalizing defaults yet (allowing callers to apply overrides before
// calling NormalizeOpenShellConfig).
func DecodeOpenShellConfigJSON(raw []byte) (*OpenShellConfig, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !bytes.HasPrefix(trimmed, []byte("{")) {
		return nil, errors.New("openshell config JSON must be an object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var cfg OpenShellConfig
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("invalid openshell config JSON: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("invalid openshell config JSON: unexpected trailing data")
	}
	return &cfg, nil
}

// ParseOpenShellConfigJSON strictly decodes and normalizes an OpenShellConfig JSON object.
func ParseOpenShellConfigJSON(raw []byte) (*OpenShellConfig, error) {
	cfg, err := DecodeOpenShellConfigJSON(raw)
	if err != nil {
		return nil, err
	}
	return NormalizeOpenShellConfig(cfg)
}

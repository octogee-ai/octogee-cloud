package classpolicy

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

var (
	isolatedWorkspaceSlugRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

	isolatedSecretRefProviders = map[string]bool{
		"gcp-secret-manager": true,
		"octogee-mattermost": true,
	}

	inlineSecretKeys = map[string]bool{
		"apiKey":   true,
		"key":      true,
		"token":    true,
		"secret":   true,
		"password": true,
		"botToken": true,
		"keyRef":   true,
		"tokenRef": true,
	}

	openclawFullOperatorScopes = []any{
		"operator.admin",
		"operator.read",
		"operator.write",
		"operator.approvals",
		"operator.questions",
		"operator.pairing",
	}
)

func isSafeIsolatedSecretRef(v any) bool {
	ref := objectValue(v)
	if ref == nil {
		return false
	}
	if _, ok := ref["id"].(string); !ok {
		return false
	}
	provider, _ := ref["provider"].(string)
	source, _ := ref["source"].(string)
	if !isolatedSecretRefProviders[provider] {
		return false
	}
	return (source == "exec" && provider == "gcp-secret-manager") ||
		(source == "file" && provider == "octogee-mattermost")
}

func sanitizeIsolatedSecretReferences(value any) any {
	if arr, ok := value.([]any); ok {
		out := make([]any, 0, len(arr))
		for _, child := range arr {
			if isSecretRef(child) {
				if isSafeIsolatedSecretRef(child) {
					out = append(out, child)
				}
				continue
			}
			out = append(out, sanitizeIsolatedSecretReferences(child))
		}
		return out
	}
	if rec := objectValue(value); rec != nil {
		for k, child := range rec {
			if inlineSecretKeys[k] {
				if _, isStr := child.(string); isStr {
					delete(rec, k)
					continue
				}
			}
			if isSecretRef(child) {
				if !isSafeIsolatedSecretRef(child) {
					delete(rec, k)
				}
				continue
			}
			rec[k] = sanitizeIsolatedSecretReferences(child)
		}
		return rec
	}
	return value
}

func projectIsolatedSecretProviders(config map[string]any, openclawDir string) {
	sanitizeIsolatedSecretReferences(config)
	projectAgentStoreSecretRef(config)
	secrets := ensureObject(config, "secrets")
	providers := objectValue(secrets["providers"])
	if providers == nil {
		providers = map[string]any{}
	}
	secrets["providers"] = providers
	providers["gcp-secret-manager"] = map[string]any{
		"source":  "exec",
		"command": "/octogee/scripts/secret-resolver.mjs",
		"passEnv": []any{
			"FLEET_BROKER_URL",
			"OCTOGEE_API_URL",
			"OCTOGEE_API_SA_TOKEN_PATH",
			"INTERNAL_SERVICE_KEY",
			"OPENCLAW_AGENTS_DIR",
			"OPENCLAW_DIR",
			"GATEWAY_ID",
			"HOME",
		},
		"jsonOnly":  true,
		"timeoutMs": 45000,
	}
	providers["octogee-mattermost"] = map[string]any{
		"source": "file",
		"path":   filepath.Join(openclawDir, "secrets", "mattermost-accounts.json"),
		"mode":   "json",
	}
}

func preserveIsolatedPluginConfiguration(config map[string]any) {
	plugins := objectValue(config["plugins"])
	if plugins == nil {
		return
	}
	delete(plugins, "load")
	delete(plugins, "installs")
}

func applyIsolatedTalkDefaults(config map[string]any) {
	addIsolatedToolCapabilities(config, []string{"screen", "talk_voice"})
	plugins := ensureObject(config, "plugins")
	entries := ensureObject(plugins, "entries")
	voice := ensureObject(entries, "octogee-voice-tools")
	if _, exists := voice["enabled"]; !exists || voice["enabled"] == nil {
		voice["enabled"] = true
	}
	voice["config"] = map[string]any{
		"brokerUrl": fleetBrokerURLTemplate,
		"tokenPath": apiSATokenPathTemplate,
	}
	talk := ensureObject(config, "talk")
	if _, exists := talk["realtime"]; !exists || talk["realtime"] == nil {
		talk["realtime"] = map[string]any{
			"provider": "octogee-openai",
			"providers": map[string]any{
				"octogee-openai": map[string]any{"model": "gpt-live-1"},
				"octogee":        map[string]any{},
			},
			"mode":           "realtime",
			"transport":      "gateway-relay",
			"brain":          "agent-consult",
			"consultRouting": "provider-direct",
		}
	}
}

func openClawProxyOrigin(lookup func(string) string) (string, error) {
	const errMsg = "per-user proxy authentication requires API_PUBLIC_URL to be an HTTP(S) origin"
	raw := lookup("API_PUBLIC_URL")
	if raw == "" || strings.ContainsAny(raw, "?#") {
		return "", errors.New(errMsg)
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.Opaque != "" {
		return "", errors.New(errMsg)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" {
		return "", errors.New(errMsg)
	}
	var hostPart, portPart string
	if strings.HasPrefix(parsed.Host, "[") {
		end := strings.IndexByte(parsed.Host, ']')
		if end <= 1 || strings.Contains(parsed.Host[:end], "%") {
			return "", errors.New(errMsg)
		}
		hostPart = strings.ToLower(parsed.Host[:end+1])
		rest := parsed.Host[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", errors.New(errMsg)
			}
			portPart = rest[1:]
		}
	} else {
		if strings.Count(parsed.Host, ":") > 1 {
			return "", errors.New(errMsg)
		}
		h, p, hasColon := strings.Cut(parsed.Host, ":")
		if h == "" {
			return "", errors.New(errMsg)
		}
		hostPart = strings.ToLower(h)
		if hasColon {
			portPart = p
		}
	}
	if portPart != "" {
		for i := 0; i < len(portPart); i++ {
			if portPart[i] < '0' || portPart[i] > '9' {
				return "", errors.New(errMsg)
			}
		}
		portNum, err := strconv.Atoi(portPart)
		if err != nil || portNum < 0 || portNum > 65535 {
			return "", errors.New(errMsg)
		}
		isDefault := (parsed.Scheme == "http" && portNum == 80) ||
			(parsed.Scheme == "https" && portNum == 443)
		if !isDefault {
			hostPart += ":" + strconv.Itoa(portNum)
		}
	}
	return parsed.Scheme + "://" + hostPart, nil
}

func openClawIdentityScopes(ownerUID string) map[string]any {
	cloneScopes := func() []any {
		return sysconfig.CloneValue(openclawFullOperatorScopes).([]any)
	}
	out := map[string]any{
		"svc:gateway-edge":        cloneScopes(),
		"svc:octogee-provisioner": cloneScopes(),
	}
	if trimmed := strings.TrimSpace(ownerUID); trimmed != "" {
		out[trimmed] = cloneScopes()
	}
	return out
}

func withOpenClawOperatorRoles(existing any, workspaceSlug string) (map[string]any, error) {
	memberAgents := []any{}
	if workspaceSlug != "" {
		if !isolatedWorkspaceSlugRe.MatchString(workspaceSlug) {
			return nil, fmt.Errorf("invalid gateway workspace slug")
		}
		memberAgents = []any{"octogee-" + workspaceSlug + "-coach"}
	}
	cloneScopes := func() []any {
		return sysconfig.CloneValue(openclawFullOperatorScopes).([]any)
	}
	canonicalDefs := map[string]any{
		"member": map[string]any{
			"sessions": map[string]any{"others": "none"},
			"agents":   memberAgents,
			"scopes":   []any{"operator.read", "operator.write", "operator.questions"},
		},
		"admin": map[string]any{
			"sessions": map[string]any{"others": "write"},
			"agents":   "*",
			"scopes":   cloneScopes(),
		},
		"service": map[string]any{
			"sessions": map[string]any{"others": "write"},
			"agents":   "*",
			"scopes":   cloneScopes(),
		},
	}
	rolesMap := objectValue(existing)
	if rolesMap == nil {
		return map[string]any{
			"default":     "member",
			"definitions": canonicalDefs,
		}, nil
	}
	out := maps.Clone(rolesMap)
	defs := map[string]any{}
	if curDefs := objectValue(rolesMap["definitions"]); curDefs != nil {
		maps.Copy(defs, curDefs)
	}
	maps.Copy(defs, canonicalDefs)
	out["definitions"] = defs
	return out, nil
}

func applyControlIdentityPolicy(config map[string]any, lookup func(string) string, claim *identity.UserClaimRecord) error {
	perUser := strings.TrimSpace(lookup("OPENCLAW_CONTROL_IDENTITY")) == "per-user"
	plugins := ensureObject(config, "plugins")
	entries := ensureObject(plugins, "entries")
	entries["octogee-identity-tools"] = map[string]any{"enabled": perUser}

	if perUser {
		applyIsolatedTalkDefaults(config)
		gateway := ensureObject(config, "gateway")
		auth := ensureObject(gateway, "auth")
		delete(auth, "token")
		delete(auth, "allowTailscale")
		auth["mode"] = "trusted-proxy"
		auth["trustedProxy"] = map[string]any{
			"userHeader":      "x-octogee-user",
			"requiredHeaders": []any{"x-octogee-proxy"},
			"allowLoopback":   true,
			"deviceAutoApprove": map[string]any{
				"enabled": true,
				"scopes":  sysconfig.CloneValue(openclawFullOperatorScopes).([]any),
			},
		}
		var ownerUID, builderSlug string
		if claim != nil {
			ownerUID = claim.OwnerUID
			builderSlug = claim.BuilderSlug
		}
		auth["identityScopes"] = openClawIdentityScopes(ownerUID)
		if lookup("OCTOGEE_DURABLE_REBUILD_HELD") == "true" {
			origin, err := openClawProxyOrigin(lookup)
			if err != nil {
				return err
			}
			controlUI := ensureObject(gateway, "controlUi")
			controlUI["allowedOrigins"] = []any{origin}
		}
		gateway["trustedProxies"] = []any{"127.0.0.1", "::1"}
		roles, err := withOpenClawOperatorRoles(gateway["roles"], builderSlug)
		if err != nil {
			return err
		}
		gateway["roles"] = roles

		if allow, ok := plugins["allow"].([]any); ok {
			combined := append(append([]any(nil), allow...), "octogee-identity-tools", "octogee-voice-tools", "talk-voice")
			plugins["allow"] = dedupeAnySlice(combined)
		}
		return nil
	}

	gateway := objectValue(config["gateway"])
	if gateway == nil {
		return nil
	}
	if auth := objectValue(gateway["auth"]); auth != nil {
		_, hasTrustedProxy := auth["trustedProxy"]
		if auth["mode"] == "trusted-proxy" || hasTrustedProxy {
			auth["mode"] = "token"
			delete(auth, "trustedProxy")
		}
	}
	delete(gateway, "trustedProxies")
	delete(gateway, "roles")
	return nil
}

func applyIsolatedPolicy(config map[string]any, openclawDir string, lookup func(string) string) error {
	projectMattermostAccounts(config, false)
	agents := ensureObject(config, "agents")
	defaults := ensureObject(agents, "defaults")
	modelPolicy := ensureObject(defaults, "modelPolicy")
	modelPolicy["allow"] = []any{}

	convergePlatformCapabilities(config, true)
	preserveIsolatedPluginConfiguration(config)
	if err := applyIsolatedOpenShellPolicy(config, lookup); err != nil {
		return err
	}
	projectIsolatedSecretProviders(config, openclawDir)
	claim, err := identity.ReadUserClaim(openclawDir, strings.TrimSpace(lookup("GATEWAY_ID")))
	if err != nil {
		return err
	}
	return applyControlIdentityPolicy(config, lookup, claim)
}

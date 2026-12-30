package sysconfig

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
)

const (
	platformMattermostBaseURL = "${MM_URL}"
	fleetBrokerURLPlaceholder = "${FLEET_BROKER_URL}"
	saTokenPathPlaceholder    = "${OCTOGEE_API_SA_TOKEN_PATH}"
	openclawEdgeServiceID     = "svc:gateway-edge"
	openclawProvServiceID     = "svc:octogee-provisioner"
)

var (
	mattermostIDRe             = regexp.MustCompile(`^[a-z0-9]{26}$`)
	workspaceSlugRuleRe        = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	absentSentinel             = &struct{ absent bool }{absent: true}
	openclawTrustedProxies     = []any{"127.0.0.1", "::1"}
	openclawFullOperatorScopes = []any{
		"operator.admin",
		"operator.read",
		"operator.write",
		"operator.approvals",
		"operator.questions",
		"operator.pairing",
	}
	requiredPlugins = []string{
		"mattermost",
		"anthropic",
		"memory-core",
		"octogee-chat-tools",
		"octogee-activity-tools",
		"octogee-access-tools",
		"octogee-connector-tools",
		"octogee-ops-tools",
		"octogee-project-tools",
		"octogee-board-tools",
		"octogee-status-tools",
		"octogee-broker-tools",
		"octogee-web-tools",
		"octogee-workspace-tools",
		"parallel",
	}
	retiredPlugins = []string{
		"octogee-computer-tools",
		"octogee-mattermost-tools",
		"octogee-router",
		"octogee-preview-tools",
		"octogee-publish-tools",
	}
	userCodeDeniedTools = []string{
		"exec", "process", "subagents", "sessions_spawn", "terminal",
		"preview_start", "preview_stop", "preview_list", "octogee_publish",
		"bundle-mcp", "skill_workshop", "skill_library",
		"conversations_list", "conversations_send", "conversations_turn",
		"browser", "computer", "gateway", "plugins", "secrets",
		"apply_patch", "code_execution", "sessions", "sessions_create",
		"sessions_search", "session_project",
		"octogee_openshell_egress_request",
	}
	sharedCoachCoreTools = []string{
		"decision_evaluate", "ls", "read", "write", "edit",
		"web_search", "web_fetch", "x_search", "memory_search", "memory_get",
		"personal_instructions", "presence", "sessions_list", "sessions_history",
		"sessions_send", "agents_wait", "sessions_yield", "session_status",
		"suggest_task", "dismiss_task", "screen", "theme", "dashboard", "portal",
		"github_identity_status", "github_publish", "get_goal", "create_goal",
		"update_goal", "progress_card", "ask_user", "skills_search", "skills_read",
		"view_image", "image_generate", "music_generate", "video_generate",
	}
	userStructuredAvailableTools = []string{
		"automations", "workspace_commit", "octogee_project_commit",
		"octogee_project_capability", "octogee_project_build", "octogee_project_test",
		"octogee_project_preview", "octogee_project_run_status", "octogee_project_publish",
		"octogee_project_rollback", "octogee_project_services", "octogee_project_server_logs",
		"octogee_project_attach_services", "octogee_project_deploy_rules",
		"octogee_project_enable_database",
		"octogee_project_restore_database", "octogee_project_set_recipe",
		"octogee_board_list", "octogee_board_card_read", "octogee_board_card_create",
		"octogee_board_card_update", "octogee_board_card_move", "octogee_board_card_comment",
	}
	userWorkflowTools = []string{
		"automations", "message", "octogee_project_create", "octogee_project_delegate",
		"octogee_project_commit", "octogee_project_list", "octogee_project_set_recipe",
		"octogee_project_capability", "octogee_project_build", "octogee_project_test",
		"octogee_project_preview", "octogee_project_run_status", "octogee_project_publish",
		"octogee_project_rollback", "octogee_project_services", "octogee_project_server_logs",
		"octogee_project_attach_services", "octogee_project_deploy_rules",
		"octogee_project_enable_database",
		"octogee_project_restore_database", "octogee_board_list", "octogee_board_card_read",
		"octogee_board_card_create", "octogee_board_card_update", "octogee_board_card_move",
		"octogee_board_card_comment", "workspace_commit", "brave_search", "tavily_search",
		"tavily_extract", "octogee_chat_search", "octogee_chat_history",
		"octogee_chat_set_identity", "octogee_connection_request", "octogee_status",
		"octogee_ask_ops", "octogee_google_calendar_events", "octogee_google_calendar_create",
		"octogee_google_calendar_create_approved", "octogee_google_calendar_update",
		"octogee_google_calendar_update_approved", "octogee_google_calendar_delete",
		"octogee_google_calendar_delete_approved", "octogee_google_gmail_search",
		"octogee_google_gmail_get", "octogee_google_gmail_triage",
		"octogee_google_gmail_triage_approved", "octogee_google_gmail_draft_create",
		"octogee_google_gmail_draft_create_approved", "octogee_google_gmail_draft_send",
		"octogee_google_gmail_draft_send_approved", "octogee_google_drive_read",
		"octogee_google_docs_read", "octogee_google_docs_write", "octogee_google_contacts_read",
		"octogee_google_tasks_lists", "octogee_google_tasks_list", "octogee_google_tasks_add",
		"octogee_google_tasks_add_approved", "octogee_google_tasks_update",
		"octogee_google_tasks_update_approved", "octogee_google_sheets_read",
		"octogee_google_sheets_write", "octogee_obsidian_read", "octogee_obsidian_write",
		"octogee_owner_automations",
	}
	projectAgentAllowedTools = []string{
		"octogee_chat_set_identity", "octogee_connection_request", "octogee_ask_ops",
		"message", "read", "ls", "write", "edit", "web_search", "web_fetch",
		"brave_search", "tavily_search", "tavily_extract", "octogee_project_build",
		"octogee_project_capability", "octogee_project_test", "octogee_project_preview",
		"octogee_project_run_status", "octogee_project_services", "octogee_project_server_logs",
		"octogee_project_commit", "octogee_project_set_recipe", "octogee_board_list",
		"octogee_board_card_read", "octogee_board_card_create", "octogee_board_card_update",
		"octogee_board_card_move", "octogee_board_card_comment",
	}
	sharedUnknownAgentAllowedTools = []string{"session_status"}
	brokerProviderDeclarations     = [][2]string{
		{"platform-openrouter", "OPENROUTER_BASE_URL"},
		{"platform-openai", "PLATFORM_OPENAI_BASE_URL"},
		{"platform-vertex", "PLATFORM_VERTEX_BASE_URL"},
		{"platform-meta", "PLATFORM_META_BASE_URL"},
	}
	platformOwnedConnectionKeys   = []string{"network", "interactions", "callbackBaseUrl"}
	sharedGatewayAgentEntryFields = [][]string{{"id"}, {"workspace"}, {"agentDir"}, {"model"}}
)

type PlatformInvariantPolicyError struct {
	Code  string
	Paths []string
}

func (e *PlatformInvariantPolicyError) Error() string {
	return "platform-owned config paths changed: " + strings.Join(e.Paths, ", ")
}

type InvariantContext struct {
	GatewayClass      string
	GatewayID         string
	APIOrigin         string
	ControlIdentity   string
	OwnerUID          string
	WorkspaceSlug     string
	BrokerProviderEnv map[string]string
	HasBrokerEnv      bool
}

func InvariantContextFromEnv(lookup func(string) string) InvariantContext {
	if lookup == nil {
		lookup = os.Getenv
	}
	rawClass := lookup("GATEWAY_CLASS")
	if rawClass == "" {
		rawClass = lookup("GATEWAY_PROFILE")
	}
	if rawClass == "" {
		rawClass = "shared"
	}
	gwClass := "shared"
	if identity.IsIsolatedGatewayClassValue(rawClass) {
		gwClass = "isolated"
	}
	controlID := "shared-operator"
	if strings.TrimSpace(lookup("OPENCLAW_CONTROL_IDENTITY")) == "per-user" {
		controlID = "per-user"
	}
	var ownerUID, workspaceSlug string
	if gwClass == "isolated" {
		if claim, err := identity.ReadUserClaimFromEnv(lookup); err == nil && claim != nil {
			ownerUID = claim.OwnerUID
			workspaceSlug = claim.BuilderSlug
		}
	}
	return InvariantContext{
		GatewayClass:    gwClass,
		GatewayID:       lookup("GATEWAY_ID"),
		APIOrigin:       lookup("API_PUBLIC_URL"),
		ControlIdentity: controlID,
		OwnerUID:        ownerUID,
		WorkspaceSlug:   workspaceSlug,
		HasBrokerEnv:    true,
		BrokerProviderEnv: map[string]string{
			"OPENROUTER_BASE_URL":      lookup("OPENROUTER_BASE_URL"),
			"PLATFORM_OPENAI_BASE_URL": lookup("PLATFORM_OPENAI_BASE_URL"),
			"PLATFORM_VERTEX_BASE_URL": lookup("PLATFORM_VERTEX_BASE_URL"),
			"PLATFORM_META_BASE_URL":   lookup("PLATFORM_META_BASE_URL"),
		},
	}
}

func sharedCoachAllowedTools() []string {
	out := make([]string, 0, len(sharedCoachCoreTools)+len(userWorkflowTools))
	out = append(out, sharedCoachCoreTools...)
	out = append(out, userWorkflowTools...)
	return out
}

func productivityToolNames() []string {
	var out []string
	for _, t := range userWorkflowTools {
		if strings.HasPrefix(t, "octogee_google_") || strings.HasPrefix(t, "octogee_obsidian_") {
			out = append(out, t)
		}
	}
	return out
}

func projectAgentDeniedTools() []string {
	prod := productivityToolNames()
	tail := []string{
		"exec", "process", "subagents", "sessions_spawn", "terminal",
		"preview_start", "preview_stop", "preview_list", "octogee_publish",
		"workspace_commit", "octogee_project_create", "octogee_project_delegate",
		"octogee_project_publish", "octogee_project_rollback",
		"octogee_project_attach_services", "octogee_project_deploy_rules",
		"octogee_project_enable_database",
		"octogee_project_restore_database", "octogee_status",
		"octogee_chat_search", "octogee_chat_history", "octogee_owner_automations",
		"bundle-mcp", "automations", "skill_workshop", "skill_library",
		"conversations_list", "conversations_send", "conversations_turn",
		"browser", "computer", "gateway", "plugins", "secrets",
		"apply_patch", "code_execution", "sessions", "sessions_create",
		"sessions_search", "session_project",
		"octogee_openshell_egress_request",
	}
	out := make([]string, 0, len(prod)+len(tail))
	out = append(out, prod...)
	out = append(out, tail...)
	return out
}

type platformInvariant struct {
	kind          string
	path          string
	value         any
	values        []string
	platformOwned bool
	project       bool
}

func PlatformBrokerProviderDeclarations(env map[string]string) map[string]map[string]any {
	return platformBrokerProviderDeclarations(env)
}

func UserCodeDeniedTools() []string {
	out := make([]string, len(userCodeDeniedTools))
	copy(out, userCodeDeniedTools)
	return out
}

func SharedCoachCoreTools() []string {
	return slices.Clone(sharedCoachCoreTools)
}

func SharedCoachAllowedTools() []string {
	return sharedCoachAllowedTools()
}

func UserStructuredAvailableTools() []string {
	return slices.Clone(userStructuredAvailableTools)
}

func SharedUnknownAgentAllowedTools() []string {
	out := make([]string, len(sharedUnknownAgentAllowedTools))
	copy(out, sharedUnknownAgentAllowedTools)
	return out
}

func UserWorkflowTools() []string {
	return slices.Clone(userWorkflowTools)
}

func ProductivityToolNames() []string {
	return productivityToolNames()
}

func ProjectAgentAllowedTools() []string {
	return slices.Clone(projectAgentAllowedTools)
}

func ProjectAgentDeniedTools() []string {
	return projectAgentDeniedTools()
}

func CloneValue(v any) any {
	return cloneValue(v)
}

func JSONEqual(a, b any) bool {
	return jsonEqual(a, b)
}

func platformBrokerProviderDeclarations(env map[string]string) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, pair := range brokerProviderDeclarations {
		if base := strings.TrimSpace(env[pair[1]]); base != "" {
			out[pair[0]] = map[string]any{
				"baseUrl": base,
				"models":  []any{},
			}
		}
	}
	return out
}

func openclawOperatorRoles(workspaceSlug string) (map[string]any, error) {
	memberAgents := []any{}
	if workspaceSlug != "" {
		if !workspaceSlugRuleRe.MatchString(workspaceSlug) {
			return nil, fmt.Errorf("invalid gateway workspace slug")
		}
		memberAgents = []any{"octogee-" + workspaceSlug + "-coach"}
	}
	return map[string]any{
		"default": "member",
		"definitions": map[string]any{
			"member": map[string]any{
				"sessions": map[string]any{"others": "none"},
				"agents":   memberAgents,
				"scopes":   []any{"operator.read", "operator.write", "operator.questions"},
			},
			"admin": map[string]any{
				"sessions": map[string]any{"others": "write"},
				"agents":   "*",
				"scopes":   cloneSlice(openclawFullOperatorScopes),
			},
			"service": map[string]any{
				"sessions": map[string]any{"others": "write"},
				"agents":   "*",
				"scopes":   cloneSlice(openclawFullOperatorScopes),
			},
		},
	}, nil
}

func openclawIdentityScopes(ownerUID string) map[string]any {
	out := map[string]any{
		openclawEdgeServiceID: cloneSlice(openclawFullOperatorScopes),
		openclawProvServiceID: cloneSlice(openclawFullOperatorScopes),
	}
	if owner := strings.TrimSpace(ownerUID); owner != "" {
		out[owner] = cloneSlice(openclawFullOperatorScopes)
	}
	return out
}

func buildInvariantTable(ctx InvariantContext) ([]platformInvariant, error) {
	isolated := ctx.GatewayClass == "isolated"
	gatewayID := strings.TrimSpace(ctx.GatewayID)
	apiOrigin := strings.TrimRight(strings.TrimSpace(ctx.APIOrigin), "/")
	if isolated && (gatewayID == "" || apiOrigin == "") {
		return nil, fmt.Errorf("gatewayId and apiOrigin are required for isolated config invariants")
	}
	perUser := isolated && ctx.ControlIdentity == "per-user"
	var table []platformInvariant

	table = append(table,
		platformInvariant{kind: "exact", path: "meta.migrations.skillWorkshopPlugin", value: true},
		platformInvariant{kind: "exact", path: "discovery.mdns.mode", value: "off"},
		platformInvariant{kind: "exact", path: "gateway.port", value: float64(18789)},
		platformInvariant{kind: "exact", path: "gateway.mode", value: "local"},
		platformInvariant{kind: "exact", path: "gateway.bind", value: "lan"},
		platformInvariant{kind: "exact", path: "plugins.entries.octogee-identity-tools.enabled", value: perUser},
	)
	if perUser {
		table = append(table, platformInvariant{kind: "required-array", path: "plugins.allow", values: []string{"octogee-identity-tools"}})
	}
	authMode := "token"
	if perUser {
		authMode = "trusted-proxy"
	}
	table = append(table, platformInvariant{kind: "exact", path: "gateway.auth.mode", value: authMode})
	if perUser {
		table = append(table,
			platformInvariant{kind: "exact", path: "gateway.auth.trustedProxy", value: map[string]any{
				"userHeader":      "x-octogee-user",
				"requiredHeaders": []any{"x-octogee-proxy"},
				"allowLoopback":   true,
				"deviceAutoApprove": map[string]any{
					"enabled": true,
					"scopes":  cloneSlice(openclawFullOperatorScopes),
				},
			}},
			platformInvariant{kind: "exact", path: "gateway.auth.identityScopes", value: openclawIdentityScopes(ctx.OwnerUID)},
			platformInvariant{kind: "exact", path: "gateway.trustedProxies", value: cloneSlice(openclawTrustedProxies)},
		)
		roles, err := openclawOperatorRoles(ctx.WorkspaceSlug)
		if err != nil {
			return nil, err
		}
		defs := roles["definitions"].(map[string]any)
		for _, role := range []string{"member", "admin", "service"} {
			table = append(table, platformInvariant{kind: "exact", path: "gateway.roles.definitions." + role, value: defs[role]})
		}
	} else {
		table = append(table,
			platformInvariant{kind: "exact", path: "gateway.auth.trustedProxy", value: absentSentinel},
			platformInvariant{kind: "exact", path: "gateway.auth.identityScopes", value: absentSentinel},
			platformInvariant{kind: "exact", path: "gateway.trustedProxies", value: absentSentinel},
			platformInvariant{kind: "exact", path: "gateway.roles", value: absentSentinel},
		)
	}

	allowedOrigins := []any{"http://localhost:18789", "http://127.0.0.1:18789"}
	var basePath any = absentSentinel
	if isolated {
		allowedOrigins = []any{apiOrigin}
		basePath = "/g/" + gatewayID + "/openclaw"
	}
	table = append(table,
		platformInvariant{kind: "exact", path: "gateway.auth.token", value: absentSentinel},
		platformInvariant{kind: "exact", path: "gateway.auth.password", value: absentSentinel},
		platformInvariant{kind: "exact", path: "gateway.auth.allowTailscale", value: absentSentinel},
		platformInvariant{kind: "exact", path: "gateway.controlUi.allowedOrigins", value: allowedOrigins},
		platformInvariant{kind: "exact", path: "gateway.controlUi.basePath", value: basePath},
		platformInvariant{kind: "exact", path: "gateway.controlUi.allowInsecureAuth", value: absentSentinel},
		platformInvariant{kind: "exact", path: "gateway.controlUi.dangerouslyDisableDeviceAuth", value: absentSentinel},
		platformInvariant{kind: "exact", path: "gateway.controlUi.dangerouslyAllowHostHeaderOriginFallback", value: false},
		platformInvariant{kind: "exact", path: "logging.consoleStyle", value: "json"},
		platformInvariant{kind: "exact", path: "logging.redactSensitive", value: absentSentinel},
		platformInvariant{kind: "exact", path: "secrets.providers.octogee-mattermost", value: map[string]any{
			"source": "file",
			"path":   "/home/node/.openclaw/secrets/mattermost-accounts.json",
			"mode":   "json",
		}},
		platformInvariant{kind: "exact", path: "channels.mattermost.enabled", value: true},
	)
	if !isolated {
		table = append(table, platformInvariant{kind: "exact", path: "channels.mattermost.baseUrl", value: absentSentinel})
	}
	table = append(table,
		platformInvariant{kind: "exact", path: "channels.mattermost.network.dangerouslyAllowPrivateNetwork", value: true},
		platformInvariant{kind: "exact", path: "channels.mattermost.interactions.callbackBaseUrl", value: "${MM_INTERACTIONS_CALLBACK_BASE_URL}"},
		platformInvariant{kind: "exact", path: "channels.mattermost.interactions.allowedSourceIps", value: []any{"${MM_INTERACTIONS_ALLOWED_SOURCE_IPS}"}},
		platformInvariant{kind: "exact", path: "channels.mattermost.commands.native", value: false},
		platformInvariant{kind: "mattermost-account-projection", path: "channels.mattermost.accounts", platformOwned: !isolated},
		platformInvariant{kind: "exact", path: "models.providers.octogee-broker", value: map[string]any{"baseUrl": "${ANTHROPIC_BASE_URL}", "models": []any{}}},
	)
	if ctx.HasBrokerEnv {
		brokerProviders := platformBrokerProviderDeclarations(ctx.BrokerProviderEnv)
		for _, pair := range brokerProviderDeclarations {
			var v any = absentSentinel
			if decl, ok := brokerProviders[pair[0]]; ok {
				v = map[string]any{"baseUrl": decl["baseUrl"], "models": decl["models"]}
			}
			table = append(table, platformInvariant{kind: "exact", path: "models.providers." + pair[0], value: v})
		}
	}
	table = append(table,
		platformInvariant{kind: "exact", path: "plugins.enabled", value: true},
		platformInvariant{kind: "required-array", path: "plugins.allow", values: requiredPlugins},
		platformInvariant{kind: "forbidden-array", path: "plugins.allow", values: retiredPlugins},
	)
	for _, id := range retiredPlugins {
		table = append(table, platformInvariant{kind: "exact", path: "plugins.entries." + id, value: absentSentinel})
	}
	for _, id := range requiredPlugins {
		if id == "memory-core" {
			continue
		}
		table = append(table, platformInvariant{kind: "exact", path: "plugins.entries." + id + ".enabled", value: true})
	}
	pluginConfigs := map[string]map[string]any{
		"octogee-activity-tools": {"heartbeatMs": float64(5000)},
		"octogee-chat-tools": {
			"siteUrl": "${MM_SITE_URL}", "brokerUrl": fleetBrokerURLPlaceholder,
			"tokenPath": saTokenPathPlaceholder, "customersRoot": "${CUSTOMERS_DIR}",
		},
		"octogee-access-tools":    {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		"octogee-ops-tools":       {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		"octogee-project-tools":   {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		"octogee-board-tools":     {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		"octogee-broker-tools":    {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		"octogee-status-tools":    {"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder, "gatewayClass": "${GATEWAY_CLASS}"},
		"octogee-web-tools":       {"brokerUrl": fleetBrokerURLPlaceholder, "gatewayId": "${GATEWAY_ID}", "tokenPath": saTokenPathPlaceholder},
		"octogee-workspace-tools": {},
	}
	for _, id := range []string{
		"octogee-activity-tools", "octogee-chat-tools", "octogee-access-tools",
		"octogee-ops-tools", "octogee-project-tools", "octogee-board-tools",
		"octogee-broker-tools", "octogee-status-tools", "octogee-web-tools",
		"octogee-workspace-tools",
	} {
		table = append(table, platformInvariant{kind: "exact", path: "plugins.entries." + id + ".config", value: pluginConfigs[id]})
	}
	if perUser {
		table = append(table, platformInvariant{
			kind:  "exact",
			path:  "plugins.entries.octogee-voice-tools.config",
			value: map[string]any{"brokerUrl": fleetBrokerURLPlaceholder, "tokenPath": saTokenPathPlaceholder},
		})
	}
	pluginFields := [][2]any{
		{"plugins.entries.octogee-connector-tools.config.brokerUrl", fleetBrokerURLPlaceholder},
		{"plugins.entries.octogee-connector-tools.config.tokenPath", saTokenPathPlaceholder},
		{"plugins.entries.octogee-connector-tools.config.requireWriteApproval", absentSentinel},
		{"plugins.entries.octogee-chat-tools.hooks.allowPromptModification", true},
		{"plugins.entries.octogee-chat-tools.hooks.allowConversationAccess", true},
		{"plugins.entries.octogee-chat-tools.hooks.timeouts.before_dispatch", float64(3000)},
		{"plugins.entries.octogee-chat-tools.hooks.timeouts.before_prompt_build", float64(3000)},
		{"plugins.entries.octogee-chat-tools.hooks.timeouts.before_agent_run", float64(3000)},
	}
	for _, pair := range pluginFields {
		table = append(table, platformInvariant{kind: "exact", path: pair[0].(string), value: pair[1]})
	}
	if !isolated {
		table = append(table,
			platformInvariant{kind: "exact", path: "commands.ownerAllowFrom", value: absentSentinel},
			platformInvariant{kind: "exact", path: "tools.elevated.enabled", value: false},
			platformInvariant{kind: "required-array", path: "tools.deny", values: userCodeDeniedTools},
			platformInvariant{kind: "forbidden-array", path: "tools.deny", values: userStructuredAvailableTools},
			platformInvariant{kind: "exact", path: "tools.profile", value: absentSentinel},
			platformInvariant{kind: "exact", path: "tools.allow", value: toAnySlice(sharedCoachAllowedTools())},
			platformInvariant{kind: "exact", path: "tools.alsoAllow", value: absentSentinel},
			platformInvariant{kind: "exact", path: "tools.exec", value: map[string]any{"mode": "deny"}},
			platformInvariant{kind: "exact", path: "tools.fs.workspaceOnly", value: true},
			platformInvariant{kind: "exact", path: "tools.sessions.visibility", value: "self"},
			platformInvariant{kind: "required-array", path: "tools.subagents.tools.deny", values: []string{"exec", "process"}},
			platformInvariant{kind: "exact", path: "gateway.terminal.enabled", value: false},
			platformInvariant{kind: "exact", path: "channels.mattermost.network", value: map[string]any{"dangerouslyAllowPrivateNetwork": true}},
			platformInvariant{kind: "exact", path: "channels.mattermost.interactions", value: map[string]any{
				"callbackBaseUrl":  "${MM_INTERACTIONS_CALLBACK_BASE_URL}",
				"allowedSourceIps": []any{"${MM_INTERACTIONS_ALLOWED_SOURCE_IPS}"},
			}},
			platformInvariant{kind: "exact", path: "commands.bash", value: false},
			platformInvariant{kind: "exact", path: "commands.config", value: false},
			platformInvariant{kind: "exact", path: "commands.mcp", value: false},
			platformInvariant{kind: "exact", path: "commands.plugins", value: false},
			platformInvariant{kind: "exact", path: "commands.debug", value: false},
			platformInvariant{kind: "exact", path: "commands.restart", value: false},
			platformInvariant{kind: "exact", path: "mcp.servers", value: absentSentinel},
			platformInvariant{kind: "exact", path: "cron.triggers.enabled", value: false},
			platformInvariant{kind: "exact", path: "skills.load.allowSymlinkTargets", value: absentSentinel},
			platformInvariant{kind: "exact", path: "skills.load.extraDirs", value: absentSentinel},
			platformInvariant{kind: "exact", path: "skills.workshop", value: absentSentinel},
			platformInvariant{kind: "required-array", path: "plugins.allow", values: []string{"skill-workshop"}},
			platformInvariant{kind: "exact", path: "plugins.entries.skill-workshop", value: map[string]any{"enabled": true, "config": map[string]any{"autonomous": map[string]any{"mode": "off"}}}},
			platformInvariant{kind: "forbidden-array", path: "plugins.allow", values: []string{"codex"}},
			platformInvariant{kind: "exact", path: "plugins.entries.codex", value: map[string]any{
				"enabled": false,
				"config":  map[string]any{"appServer": map[string]any{"sandbox": "workspace-write", "approvalPolicy": "never"}},
			}},
			platformInvariant{kind: "customer-agent-workspace", path: "agents.list[].tools.fs.workspaceOnly"},
			platformInvariant{kind: "customer-agent-workspace", path: "agents.entries.*.tools.fs.workspaceOnly"},
			platformInvariant{kind: "customer-agent-tool-policy", path: "agents.list[].tools"},
			platformInvariant{kind: "customer-agent-tool-policy", path: "agents.entries.*.tools"},
		)
	}
	return table, nil
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func cloneSlice(in []any) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = cloneValue(v)
	}
	return out
}

func cloneValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = cloneValue(item)
		}
		return out
	case []any:
		return cloneSlice(val)
	default:
		return val
	}
}

func jsonEqual(a, b any) bool {
	if a == absentSentinel || b == absentSentinel {
		return a == b
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	switch va := a.(type) {
	case int:
		return jsonEqual(float64(va), b)
	case int64:
		return jsonEqual(float64(va), b)
	case float64:
		var fb float64
		switch vb := b.(type) {
		case float64:
			fb = vb
		case int:
			fb = float64(vb)
		case int64:
			fb = float64(vb)
		default:
			return false
		}
		if math.IsNaN(va) || math.IsNaN(fb) {
			return false
		}
		return va == fb
	case bool:
		vb, ok := b.(bool)
		return ok && va == vb
	case string:
		vb, ok := b.(string)
		return ok && va == vb
	case []any:
		vb, ok := b.([]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for i := range va {
			if !jsonEqual(va[i], vb[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		vb, ok := b.(map[string]any)
		if !ok || len(va) != len(vb) {
			return false
		}
		for k, item := range va {
			other, exists := vb[k]
			if !exists || !jsonEqual(item, other) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(a, b)
	}
}

func readPath(root map[string]any, dottedPath string) any {
	var current any = root
	for _, part := range strings.Split(dottedPath, ".") {
		m, ok := current.(map[string]any)
		if !ok || m == nil {
			return absentSentinel
		}
		val, exists := m[part]
		if !exists {
			return absentSentinel
		}
		current = val
	}
	return current
}

func parentForPath(root map[string]any, dottedPath string) (map[string]any, string) {
	parts := strings.Split(dottedPath, ".")
	leaf := parts[len(parts)-1]
	current := root
	for _, part := range parts[:len(parts)-1] {
		existing, ok := current[part].(map[string]any)
		if ok && existing != nil {
			current = existing
			continue
		}
		created := map[string]any{}
		current[part] = created
		current = created
	}
	return current, leaf
}

func stringSliceContains(arr []any, target string) bool {
	for _, item := range arr {
		if s, ok := item.(string); ok && s == target {
			return true
		}
	}
	return false
}

func userAgentRecords(config map[string]any, path string) []map[string]any {
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return nil
	}
	if path == "agents.list[].tools.fs.workspaceOnly" {
		list, ok := agents["list"].([]any)
		if !ok {
			return nil
		}
		var out []map[string]any
		for _, item := range list {
			if rec, ok := item.(map[string]any); ok && rec != nil {
				out = append(out, rec)
			}
		}
		return out
	}
	entries, ok := agents["entries"].(map[string]any)
	if !ok || entries == nil {
		return nil
	}
	var out []map[string]any
	for _, item := range entries {
		if rec, ok := item.(map[string]any); ok && rec != nil {
			out = append(out, rec)
		}
	}
	return out
}

type agentEntryPair struct {
	agent   map[string]any
	agentID string
}

func userAgentEntries(config map[string]any, path string) []agentEntryPair {
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return nil
	}
	if path == "agents.list[].tools" {
		list, ok := agents["list"].([]any)
		if !ok {
			return nil
		}
		var out []agentEntryPair
		for _, item := range list {
			if rec, ok := item.(map[string]any); ok && rec != nil {
				if id, ok := rec["id"].(string); ok {
					out = append(out, agentEntryPair{agent: rec, agentID: id})
				}
			}
		}
		return out
	}
	entries, ok := agents["entries"].(map[string]any)
	if !ok || entries == nil {
		return nil
	}
	var out []agentEntryPair
	for id, item := range entries {
		if rec, ok := item.(map[string]any); ok && rec != nil {
			out = append(out, agentEntryPair{agent: rec, agentID: id})
		}
	}
	return out
}

func allowedToolsForAgent(kind identity.AgentKind) []any {
	switch kind {
	case identity.AgentKindCoach:
		return toAnySlice(sharedCoachAllowedTools())
	case identity.AgentKindProject:
		return toAnySlice(projectAgentAllowedTools)
	default:
		return toAnySlice(sharedUnknownAgentAllowedTools)
	}
}

func userToolsBySenderPolicy(agentID string) map[string]any {
	if identity.ParseAgentID(agentID).Kind == identity.AgentKindProject {
		return map[string]any{"*": map[string]any{"deny": toAnySlice(productivityToolNames())}}
	}
	return map[string]any{}
}

func agentToolPolicySatisfied(agent map[string]any, agentID string) bool {
	parsed := identity.ParseAgentID(agentID)
	tools, _ := agent["tools"].(map[string]any)
	if tools == nil {
		return false
	}
	deny, _ := tools["deny"].([]any)
	var expectedProfile any = absentSentinel
	if parsed.Kind == identity.AgentKindUnknown {
		expectedProfile = "minimal"
	}
	actualProfile, hasProfile := tools["profile"]
	if !hasProfile {
		actualProfile = absentSentinel
	}
	if !jsonEqual(actualProfile, expectedProfile) || !jsonEqual(tools["allow"], allowedToolsForAgent(parsed.Kind)) {
		return false
	}
	if _, hasAlso := tools["alsoAllow"]; hasAlso {
		return false
	}
	if parsed.Kind == identity.AgentKindProject {
		if !jsonEqual(deny, toAnySlice(projectAgentDeniedTools())) {
			return false
		}
	} else {
		for _, t := range userCodeDeniedTools {
			if !stringSliceContains(deny, t) {
				return false
			}
		}
		for _, t := range userStructuredAvailableTools {
			if stringSliceContains(deny, t) {
				return false
			}
		}
	}
	return jsonEqual(tools["toolsBySender"], userToolsBySenderPolicy(agentID))
}

func forceAgentToolPolicy(agent map[string]any, agentID string) {
	parsed := identity.ParseAgentID(agentID)
	tools, _ := agent["tools"].(map[string]any)
	if tools == nil {
		tools = map[string]any{}
		agent["tools"] = tools
	}
	if parsed.Kind == identity.AgentKindUnknown {
		tools["profile"] = "minimal"
	} else {
		delete(tools, "profile")
	}
	tools["allow"] = allowedToolsForAgent(parsed.Kind)
	delete(tools, "alsoAllow")
	var deny []string
	if rawDeny, ok := tools["deny"].([]any); ok {
		for _, item := range rawDeny {
			if s, ok := item.(string); ok {
				deny = append(deny, s)
			}
		}
	}
	if parsed.Kind == identity.AgentKindProject {
		tools["deny"] = toAnySlice(projectAgentDeniedTools())
	} else {
		availSet := map[string]bool{}
		for _, t := range userStructuredAvailableTools {
			availSet[t] = true
		}
		seen := map[string]bool{}
		var next []any
		for _, t := range deny {
			if !availSet[t] {
				next = append(next, t)
				seen[t] = true
			}
		}
		for _, t := range userCodeDeniedTools {
			if !seen[t] {
				next = append(next, t)
			}
		}
		tools["deny"] = next
	}
	tools["toolsBySender"] = userToolsBySenderPolicy(agentID)
}

func mattermostAccountIDForAgentID(agentID string) string {
	parsed := identity.ParseAgentID(agentID)
	switch parsed.Kind {
	case identity.AgentKindCoach:
		return parsed.Username + "-coach"
	case identity.AgentKindProject:
		return parsed.Username + "-proj-" + parsed.Project
	default:
		return ""
	}
}

func managedMattermostAccounts(config map[string]any) map[string]identity.AgentKind {
	result := map[string]identity.AgentKind{}
	agents, _ := config["agents"].(map[string]any)
	if agents == nil {
		return result
	}
	addAgent := func(agentID string) {
		parsed := identity.ParseAgentID(agentID)
		if parsed.Kind != identity.AgentKindCoach && parsed.Kind != identity.AgentKindProject {
			return
		}
		if accountID := mattermostAccountIDForAgentID(agentID); accountID != "" {
			result[accountID] = parsed.Kind
		}
	}
	if list, ok := agents["list"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok && m != nil {
				if id, ok := m["id"].(string); ok {
					addAgent(id)
				}
			}
		}
	}
	if entries, ok := agents["entries"].(map[string]any); ok && entries != nil {
		for id := range entries {
			addAgent(id)
		}
	}
	return result
}

func mattermostRootEndpointSatisfied(mm map[string]any) bool {
	if mm == nil {
		return true
	}
	baseURL, hasBase := mm["baseUrl"]
	if !hasBase {
		return true
	}
	_, hasToken := mm["botToken"]
	return hasToken && baseURL == platformMattermostBaseURL
}

func ProjectIsolatedMattermostRootEndpoint(mm map[string]any) bool {
	if mattermostRootEndpointSatisfied(mm) {
		return false
	}
	if _, hasToken := mm["botToken"]; hasToken {
		mm["baseUrl"] = platformMattermostBaseURL
		return true
	}
	if accounts, ok := mm["accounts"].(map[string]any); ok && accounts != nil {
		for _, v := range accounts {
			if acct, ok := v.(map[string]any); ok && acct != nil {
				if _, hasBase := acct["baseUrl"]; !hasBase {
					acct["baseUrl"] = platformMattermostBaseURL
				}
			}
		}
	}
	delete(mm, "baseUrl")
	return true
}

func projectIsolatedMattermostRootEndpoint(mm map[string]any) {
	ProjectIsolatedMattermostRootEndpoint(mm)
}

func allowFromPermitted(account map[string]any, platformOwned bool) bool {
	val, exists := account["allowFrom"]
	if !exists {
		return true
	}
	arr, ok := val.([]any)
	if !ok || len(arr) != 1 {
		return false
	}
	s, ok := arr[0].(string)
	if !ok || !mattermostIDRe.MatchString(s) {
		return false
	}
	if !platformOwned {
		return true
	}
	// Shared preboot requires the mounted owner in both lists. Preserve the
	// pair, never infer a missing owner or turn a disabled group back on.
	group, _ := account["groupAllowFrom"].([]any)
	return account["dmPolicy"] == "disabled" &&
		(account["groupPolicy"] == "open" || account["groupPolicy"] == "disabled") &&
		len(group) == 1 && group[0] == s
}

func platformAgentAccountPolicySatisfied(account map[string]any, platformOwned bool) bool {
	return account["dmPolicy"] == "disabled" && allowFromPermitted(account, platformOwned)
}

func enforcePlatformAgentAccountPolicy(account map[string]any, platformOwned bool) {
	if !allowFromPermitted(account, platformOwned) {
		delete(account, "allowFrom")
	}
	account["dmPolicy"] = "disabled"
}

func ReconcileSharedGatewayMattermostAccount(account map[string]any) (map[string]any, bool) {
	out := map[string]any{
		"dmPolicy":           "disabled",
		"groupPolicy":        "open",
		"threadSessionScope": "channel",
		"commands":           map[string]any{"native": false},
	}
	// Restoring an owner list during handoff must not enable a disabled
	// channel on import or on a subsequent preboot reconciliation.
	if account["groupPolicy"] == "disabled" {
		out["groupPolicy"] = "disabled"
	}
	for _, key := range []string{"botToken", "baseUrl"} {
		if val, ok := account[key]; ok {
			out[key] = cloneValue(val)
		}
	}
	for _, key := range []string{"allowFrom", "groupAllowFrom"} {
		ids := mattermostUserIDs(account[key])
		if len(ids) == 0 {
			out["groupPolicy"] = "disabled"
			return out, false
		}
		out[key] = ids
	}
	if enabled, ok := account["enabled"].(bool); ok {
		out["enabled"] = enabled
	}
	maps.Copy(out, mattermostChannelPolicy(account))
	return out, true
}

var mattermostChatmodes = []string{"oncall", "onmessage", "onchar"}

func mattermostChannelPolicy(account map[string]any) map[string]any {
	policy := map[string]any{}
	if mode, ok := account["chatmode"].(string); ok && slices.Contains(mattermostChatmodes, mode) {
		policy["chatmode"] = mode
	}
	if mention, ok := account["requireMention"].(bool); ok {
		policy["requireMention"] = mention
	}
	if val, ok := account["groups"]; ok && val == nil {
		policy["groups"] = nil
	}
	if groups, ok := account["groups"].(map[string]any); ok {
		out := map[string]any{}
		for channelID, raw := range groups {
			group, ok := raw.(map[string]any)
			if !ok || (channelID != "*" && !mattermostIDRe.MatchString(channelID)) {
				continue
			}
			entry := map[string]any{}
			for _, key := range []string{"requireMention", "requireMentionInBotThreads"} {
				if v, ok := group[key].(bool); ok {
					entry[key] = v
				}
			}
			out[channelID] = entry
		}
		policy["groups"] = out
	}
	return policy
}

func mattermostUserIDs(val any) []any {
	list, _ := val.([]any)
	ids := []any{}
	for _, item := range list {
		if s, ok := item.(string); ok && mattermostIDRe.MatchString(s) && !slices.Contains(ids, any(s)) {
			ids = append(ids, s)
		}
	}
	return ids
}

func secretRefMatches(value any, accountID string) bool {
	ref, ok := value.(map[string]any)
	if !ok || ref == nil {
		return false
	}
	expected, err := mmsecrets.SecretRef(accountID)
	if err != nil {
		return false
	}
	return jsonEqual(ref, expected.AsMap())
}

func accountProjectionSatisfied(config map[string]any, platformOwned bool) bool {
	mm, _ := readPath(config, "channels.mattermost").(map[string]any)
	if !platformOwned && !mattermostRootEndpointSatisfied(mm) {
		return false
	}
	accountsRaw := readPath(config, "channels.mattermost.accounts")
	if accountsRaw == absentSentinel {
		return true
	}
	accounts, ok := accountsRaw.(map[string]any)
	if !ok || accounts == nil {
		return false
	}
	managed := managedMattermostAccounts(config)
	for accountID, rawAcct := range accounts {
		acct, _ := rawAcct.(map[string]any)
		_, isManaged := managed[accountID]
		if !platformOwned {
			if isManaged && (acct == nil || !platformAgentAccountPolicySatisfied(acct, false)) {
				return false
			}
			continue
		}
		if !isManaged || acct == nil || !secretRefMatches(acct["botToken"], accountID) ||
			acct["baseUrl"] != platformMattermostBaseURL || !platformAgentAccountPolicySatisfied(acct, true) {
			return false
		}
		for _, k := range platformOwnedConnectionKeys {
			if _, exists := acct[k]; exists {
				return false
			}
		}
	}
	return true
}

func reconcileMattermostAccounts(config map[string]any, platformOwned bool) {
	mm, _ := readPath(config, "channels.mattermost").(map[string]any)
	if !platformOwned && mm != nil {
		projectIsolatedMattermostRootEndpoint(mm)
	}
	accountsRaw := readPath(config, "channels.mattermost.accounts")
	if accountsRaw == absentSentinel {
		return
	}
	accounts, ok := accountsRaw.(map[string]any)
	if !ok || accounts == nil {
		parent, leaf := parentForPath(config, "channels.mattermost.accounts")
		parent[leaf] = map[string]any{}
		return
	}
	managed := managedMattermostAccounts(config)
	for accountID, rawAcct := range accounts {
		acct, _ := rawAcct.(map[string]any)
		_, isManaged := managed[accountID]
		if !platformOwned {
			if isManaged && acct != nil {
				enforcePlatformAgentAccountPolicy(acct, false)
			}
			continue
		}
		if !isManaged || acct == nil {
			delete(accounts, accountID)
			continue
		}
		if ref, err := mmsecrets.SecretRef(accountID); err == nil {
			acct["botToken"] = ref.AsMap()
		}
		acct["baseUrl"] = platformMattermostBaseURL
		enforcePlatformAgentAccountPolicy(acct, true)
		for _, k := range platformOwnedConnectionKeys {
			delete(acct, k)
		}
	}
}

func invariantSatisfied(config map[string]any, inv platformInvariant) bool {
	switch inv.kind {
	case "customer-agent-workspace":
		for _, rec := range userAgentRecords(config, inv.path) {
			tools, _ := rec["tools"].(map[string]any)
			fsCfg, _ := tools["fs"].(map[string]any)
			if fsCfg["workspaceOnly"] != true {
				return false
			}
		}
		return true
	case "customer-agent-tool-policy":
		for _, pair := range userAgentEntries(config, inv.path) {
			if !agentToolPolicySatisfied(pair.agent, pair.agentID) {
				return false
			}
		}
		return true
	case "mattermost-account-projection":
		return accountProjectionSatisfied(config, inv.platformOwned)
	}
	actual := readPath(config, inv.path)
	switch inv.kind {
	case "exact":
		return jsonEqual(actual, inv.value)
	case "required-array":
		arr, ok := actual.([]any)
		if !ok {
			return false
		}
		for _, v := range inv.values {
			if !stringSliceContains(arr, v) {
				return false
			}
		}
		return true
	case "forbidden-array":
		arr, ok := actual.([]any)
		if !ok {
			return true
		}
		for _, v := range inv.values {
			if stringSliceContains(arr, v) {
				return false
			}
		}
		return true
	}
	return false
}

func forceAgentWorkspaceOnly(rec map[string]any) {
	tools, _ := rec["tools"].(map[string]any)
	if tools == nil {
		tools = map[string]any{}
		rec["tools"] = tools
	}
	fsCfg, _ := tools["fs"].(map[string]any)
	if fsCfg == nil {
		fsCfg = map[string]any{}
		tools["fs"] = fsCfg
	}
	fsCfg["workspaceOnly"] = true
}

func StripSharedGatewayAgentEntry(entry map[string]any, platformMemorySearch map[string]any) (map[string]any, []string) {
	agent := map[string]any{}
	for _, field := range append(slices.Clone(sharedGatewayAgentEntryFields), agentProjectionFields...) {
		if val, ok := readField(entry, field); ok {
			writeField(agent, field, val, true)
		}
	}
	if tools, ok := entry["tools"]; ok {
		agent["tools"] = cloneValue(tools)
	}
	if isDefault, ok := entry["default"].(bool); ok {
		agent["default"] = isDefault
	}
	if cwd, ok := entry["cwd"].(string); ok && cwd == entry["workspace"] {
		agent["cwd"] = cwd
	}
	if platformMemorySearch != nil {
		if memory, ok := entry["memory"]; ok && JSONEqual(memory, map[string]any{"search": platformMemorySearch}) {
			agent["memory"] = cloneValue(memory)
		}
		if search, ok := entry["memorySearch"]; ok && JSONEqual(search, platformMemorySearch) {
			agent["memorySearch"] = cloneValue(search)
		}
	}
	return agent, droppedFieldNames(entry, agent)
}

func droppedFieldNames(before, after map[string]any) []string {
	var dropped []string
	for key, val := range before {
		kept, ok := after[key]
		if !ok {
			dropped = append(dropped, key)
			continue
		}
		if inner, isMap := val.(map[string]any); isMap && key != "tools" {
			keptInner, _ := kept.(map[string]any)
			for sub := range inner {
				if _, ok := keptInner[sub]; !ok {
					dropped = append(dropped, key+"."+sub)
				}
			}
		}
	}
	sort.Strings(dropped)
	return dropped
}

func ReconcileSharedGatewayAgentEntry(id string, entry map[string]any) map[string]any {
	agent, _ := StripSharedGatewayAgentEntry(entry, nil)
	for _, key := range []string{"default", "cwd"} {
		delete(agent, key)
	}
	tools := map[string]any{}
	if deny, ok := readField(entry, []string{"tools", "deny"}); ok {
		tools["deny"] = cloneValue(deny)
	}
	agent["tools"] = tools
	forceAgentWorkspaceOnly(agent)
	forceAgentToolPolicy(agent, id)
	if identity.ParseAgentID(id).Kind == identity.AgentKindProject {
		agent["tools"].(map[string]any)["exec"] = map[string]any{"mode": "deny", "host": "node"}
	}
	return agent
}

func applyInvariant(config map[string]any, inv platformInvariant) {
	switch inv.kind {
	case "customer-agent-workspace":
		for _, rec := range userAgentRecords(config, inv.path) {
			forceAgentWorkspaceOnly(rec)
		}
		return
	case "customer-agent-tool-policy":
		for _, pair := range userAgentEntries(config, inv.path) {
			forceAgentToolPolicy(pair.agent, pair.agentID)
		}
		return
	case "mattermost-account-projection":
		reconcileMattermostAccounts(config, inv.platformOwned)
		return
	}
	parent, leaf := parentForPath(config, inv.path)
	if inv.kind == "exact" {
		if inv.value == absentSentinel {
			delete(parent, leaf)
		} else {
			parent[leaf] = cloneValue(inv.value)
		}
		return
	}
	var actual []string
	if rawArr, ok := parent[leaf].([]any); ok {
		for _, item := range rawArr {
			if s, ok := item.(string); ok {
				actual = append(actual, s)
			}
		}
	}
	if inv.kind == "required-array" {
		seen := map[string]bool{}
		var next []any
		for _, v := range actual {
			seen[v] = true
			next = append(next, v)
		}
		for _, v := range inv.values {
			if !seen[v] {
				next = append(next, v)
			}
		}
		parent[leaf] = next
		return
	}
	forbidden := map[string]bool{}
	for _, v := range inv.values {
		forbidden[v] = true
	}
	next := make([]any, 0, len(actual))
	for _, v := range actual {
		if !forbidden[v] {
			next = append(next, v)
		}
	}
	parent[leaf] = next
}

func PlatformInvariantViolations(config map[string]any, lookup func(string) string) ([]string, error) {
	ctx := InvariantContextFromEnv(lookup)
	table, err := buildInvariantTable(ctx)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, inv := range table {
		if !invariantSatisfied(config, inv) {
			paths = append(paths, inv.path)
		}
	}
	return paths, nil
}

func AssertPlatformInvariants(config map[string]any, lookup func(string) string) error {
	paths, err := PlatformInvariantViolations(config, lookup)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		return &PlatformInvariantPolicyError{
			Code:  "platform-invariant-violation",
			Paths: paths,
		}
	}
	return nil
}

func reconcileOperatorRoles(config map[string]any, ctx InvariantContext) (bool, error) {
	if ctx.GatewayClass != "isolated" || ctx.ControlIdentity != "per-user" {
		return false, nil
	}
	gateway, _ := parentForPath(config, "gateway.roles")
	canonical, err := openclawOperatorRoles(ctx.WorkspaceSlug)
	if err != nil {
		return false, err
	}
	var next map[string]any
	if existing, ok := gateway["roles"].(map[string]any); ok && existing != nil {
		next = cloneValue(existing).(map[string]any)
		defs, _ := next["definitions"].(map[string]any)
		if defs == nil {
			defs = map[string]any{}
		} else {
			defs = cloneValue(defs).(map[string]any)
		}
		for k, v := range canonical["definitions"].(map[string]any) {
			defs[k] = v
		}
		next["definitions"] = defs
	} else {
		next = canonical
	}
	if jsonEqual(gateway["roles"], next) {
		return false, nil
	}
	gateway["roles"] = next
	return true, nil
}

func ReconcilePlatformInvariants(config map[string]any, lookup func(string) string) ([]string, error) {
	ctx := InvariantContextFromEnv(lookup)
	table, err := buildInvariantTable(ctx)
	if err != nil {
		return nil, err
	}
	rolesChanged, err := reconcileOperatorRoles(config, ctx)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var changedPaths []string
	if rolesChanged {
		seen["gateway.roles"] = true
		changedPaths = append(changedPaths, "gateway.roles")
	}
	for _, inv := range table {
		if !invariantSatisfied(config, inv) && !seen[inv.path] {
			seen[inv.path] = true
			changedPaths = append(changedPaths, inv.path)
		}
	}
	changedSet := seen
	for _, inv := range table {
		if changedSet[inv.path] {
			applyInvariant(config, inv)
		}
	}
	return changedPaths, nil
}

func ReconcilePlatformProjections(config map[string]any, lookup func(string) string) ([]string, error) {
	ctx := InvariantContextFromEnv(lookup)
	table, err := buildInvariantTable(ctx)
	if err != nil {
		return nil, err
	}
	var changedPaths []string
	seen := map[string]bool{}
	for _, inv := range table {
		isProj := (inv.kind == "exact" && inv.project) ||
			inv.kind == "mattermost-account-projection" ||
			inv.kind == "customer-agent-workspace" ||
			inv.kind == "customer-agent-tool-policy" ||
			inv.kind == "project-agent-tool-policy"
		if !isProj || invariantSatisfied(config, inv) {
			continue
		}
		applyInvariant(config, inv)
		if !seen[inv.path] {
			seen[inv.path] = true
			changedPaths = append(changedPaths, inv.path)
		}
	}
	return changedPaths, nil
}

func carriesSharedHostCodeFence(tools map[string]any) bool {
	if tools == nil {
		return false
	}
	deny, _ := tools["deny"].([]any)
	if !stringSliceContains(deny, "exec") || !stringSliceContains(deny, "process") {
		return false
	}
	fsCfg, _ := tools["fs"].(map[string]any)
	execCfg, _ := tools["exec"].(map[string]any)
	return fsCfg["workspaceOnly"] == true || execCfg["mode"] == "deny"
}

func ReconcileIsolatedGatewayAgentEntry(agentID string, entry map[string]any) map[string]any {
	agent := cloneValue(entry).(map[string]any)
	parsed := identity.ParseAgentID(agentID)
	tools, _ := agent["tools"].(map[string]any)
	if (parsed.Kind == identity.AgentKindCoach || parsed.Kind == identity.AgentKindProject) && carriesSharedHostCodeFence(tools) {
		delete(agent, "tools")
	}
	return agent
}

func marshalIndentedJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func sortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

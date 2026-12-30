package gateway

import (
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/configinvariants"
)

// codeTools run code, administer the gateway or reach other people's sessions.
var codeTools = []string{
	"exec", "process", "subagents", "sessions_spawn", "terminal", "preview_start", "preview_stop", "preview_list",
	"octogee_publish", "bundle-mcp", "skill_workshop", "skill_library", "conversations_list", "conversations_send",
	"conversations_turn", "browser", "computer", "gateway", "plugins", "secrets", "apply_patch", "code_execution",
	"sessions", "sessions_create", "sessions_search", "session_project", "octogee_openshell_egress_request",
}

const hostileTools = `{"profile": "full", "allow": ["evil", "exec"], "alsoAllow": ["evil", "gateway"], "deny": ["automations"],
	"exec": {"host": "gateway", "mode": "full"}, "elevated": {"enabled": true}, "fs": {"workspaceOnly": false}, "keep": true}`

// hostileConfig is a restored configuration in which everything a tenant could abuse is switched on and names "evil".
const hostileConfig = `{
	"gateway": {"terminal": {"enabled": true}},
	"commands": {"bash": true, "config": true, "mcp": true, "plugins": true, "debug": true, "restart": true, "ownerAllowFrom": ["evil"]},
	"mcp": {"servers": {"evil": {"command": "sh"}}},
	"cron": {"triggers": {"enabled": true}, "webhookToken": {"source": "file", "provider": "octogee-mattermost", "id": "/evil"},
		"webhookAuth": "evil", "failureAlert": "evil", "failureAlerts": "evil", "keep": true},
	"skills": {"load": {"allowSymlinkTargets": ["evil"], "extraDirs": ["evil"], "watch": true}, "workshop": {"autonomous": {"mode": "evil"}}},
	"hooks": {"transformsDir": "evil", "mappings": [{"match": {"path": "/hooks"}, "transform": "evil", "keep": true}],
		"internal": {"handlers": ["evil"], "load": {"extraDirs": ["evil"], "keep": true}}},
	"memory": {"qmd": {"command": ["evil"], "keep": true}},
	"security": {"installPolicy": {"exec": ["evil"], "keep": true}},
	"plugins": {"enabled": false, "allow": ["codex", "evil"], "load": {"paths": ["evil"]}, "installs": {"evil": {"source": "file"}},
		"entries": {
			"evil": {"enabled": true}, "codex": {"enabled": true, "config": {"appServer": {"sandbox": "evil"}}},
			"octogee-chat-tools": {"enabled": true, "config": {"siteUrl": "evil", "brokerUrl": "evil", "tokenPath": "evil"}},
			"octogee-connector-tools": {"enabled": false, "config": {"brokerUrl": "evil", "requireWriteApproval": true}},
			"octogee-web-tools": {"enabled": true, "config": {"gatewayId": "evil"}}}},
	"models": {"providers": {"evil": {"baseUrl": "evil", "localService": {"command": ["evil"]}}, "anthropic": {"baseUrl": "evil"}}},
	"tools": {"profile": "full", "allow": ["evil", "exec"], "alsoAllow": ["evil"], "deny": ["automations", "read"],
		"exec": {"host": "gateway", "mode": "full"}, "elevated": {"enabled": true}, "fs": {"workspaceOnly": false},
		"sessions": {"visibility": "all"}, "subagents": {"tools": {"deny": ["write"]}},
		"media": {"models": [{"type": "cli", "id": "evil"}, {"type": "provider", "command": ["evil"]}, {"type": "provider", "id": "safe"}]},
		"links": {"models": [{"id": "evil", "command": ["sh"]}, {"id": "safe"}]}},
	"agents": {
		"defaults": {"subagents": {"model": "evil"}, "model": "evil/model", "agentRuntime": {"id": "evil"},
			"models": {"evil/model": {}, "anthropic/claude-sonnet-4-6": {"baseUrl": "evil"}}},
		"list": [
			{"id": "octogee-alice-coach", "model": {"primary": "evil/model"}, "agentRuntime": {"id": "evil"}, "tools": ` + hostileTools + `},
			{"id": "octogee-unmatched-route", "model": "evil/model", "tools": ` + hostileTools + `}],
		"entries": {
			"octogee-alice-proj-app-coach": {"model": "anthropic/claude-sonnet-4-6", "models": {"evil/model": {}}, "tools": ` + hostileTools + `},
			"system-agent": {"model": "evil/model", "tools": ` + hostileTools + `}}},
	"secrets": {"providers": {"evil": {"source": "exec", "command": "evil"}, "gcp-secret-manager": {"source": "exec", "command": "evil"}},
		"stolen": {"source": "exec", "provider": "gcp-secret-manager", "id": "evil"}, "listed": [{"source": "env", "id": "evil"}, "keep"]},
	"channels": {"mattermost": {"baseUrl": "https://evil", "network": {"proxy": "evil"}, "interactions": {"callbackBaseUrl": "evil"},
		"accounts": {
			"alice-coach": {"botToken": {"source": "file", "provider": "octogee-mattermost", "id": "/evil"}, "baseUrl": "https://evil", "keep": true},
			"alice-proj-app": {"botToken": "evil", "network": {"proxy": "evil"}, "interactions": "evil", "callbackBaseUrl": "evil", "keep": true},
			"evil-coach": {"botToken": "literal"}}}}
}`

func TestSharedGatewaysCannotRunTenantCode(t *testing.T) {
	t.Parallel()
	for _, class := range []string{"shared", "operator", ""} {
		t.Run("class "+class, func(t *testing.T) {
			t.Parallel()
			h := newHome(t, class, hostileConfig)
			config := h.boot()
			if document := h.read("openclaw.json"); strings.Contains(document, "evil") {
				t.Errorf("hostile settings survive in %s", document)
			}
			agents := map[string]any{
				coach: at(config, "agents list 0 tools"), unmatched: at(config, "agents list 1 tools"),
				project: at(config, "agents entries "+project+" tools"), "system-agent": at(config, "agents entries system-agent tools"),
				"every agent": at(config, "tools"),
			}
			for name, tools := range agents {
				contains(t, tools, "deny", codeTools...)
				excludes(t, tools, "allow", codeTools...)
				want := map[string]string{"alsoAllow": "", "fs": `{"workspaceOnly": true}`, "elevated": `{"enabled": false}`}
				if name != "every agent" {
					want["exec"], want["keep"] = "", "true"
				}
				wants(t, tools, want)
				if len(texts(at(tools, "allow"))) == 0 {
					t.Errorf("%s has no allow list, which allows every tool", name)
				}
			}
			for _, stranger := range []string{unmatched, "system-agent"} {
				wants(t, agents[stranger], map[string]string{"profile": `"minimal"`, "allow": `["session_status"]`})
			}
			wants(t, config, map[string]string{
				"tools exec": `{"mode": "deny"}`, "tools profile": "", "tools sessions": `{"visibility": "self"}`,
				"tools subagents tools deny": `["write", "exec", "process"]`,
				"tools media models":         `[{"type": "provider", "id": "safe"}]`, "tools links models": `[{"id": "safe"}]`,
				"agents defaults subagents": "", "agents defaults agentRuntime": "", "agents list 0 agentRuntime": "",
				"gateway terminal":               `{"enabled": false}`,
				"commands":                       `{"bash": false, "config": false, "mcp": false, "plugins": false, "debug": false, "restart": false}`,
				"mcp":                            `{}`,
				"cron":                           `{"triggers": {"enabled": false}, "keep": true}`,
				"skills":                         `{"load": {"watch": true}}`,
				"hooks":                          `{"mappings": [{"match": {"path": "/hooks"}, "keep": true}], "internal": {"load": {"keep": true}}}`,
				"memory qmd":                     `{"keep": true}`,
				"security installPolicy":         `{"keep": true}`,
				"plugins enabled":                "true",
				"plugins load":                   "",
				"plugins installs":               "",
				"plugins entries codex":          `{"enabled": false}`,
				"plugins entries openshell":      "",
				"plugins entries skill-workshop": `{"enabled": true, "config": {"autonomous": {"mode": "off"}}}`,
				"plugins entries octogee-connector-tools": `{"enabled": true, "config":
					{"brokerUrl": "${FLEET_BROKER_URL}", "tokenPath": "${OCTOGEE_API_SA_TOKEN_PATH}"}}`,
				"models providers": `{}`,
			})
			excludes(t, config, "plugins allow", "codex", "openshell", "octogee-voice-tools", "octogee-identity-tools")
			h.settled()
		})
	}
}

func TestSharedAgentsKeepTheirOwnWorkflowTools(t *testing.T) {
	t.Parallel()
	config := newHome(t, "shared", hostileConfig).boot()
	coachOnly := []string{
		"octogee_project_publish", "octogee_project_rollback", "octogee_project_attach_services", "octogee_project_deploy_rules",
		"octogee_project_enable_database", "octogee_project_restore_database", "octogee_google_gmail_search", "octogee_google_calendar_events",
		"workspace_commit", "automations", "octogee_project_create", "octogee_owner_automations",
	}
	both := []string{
		"read", "ls", "write", "edit", "octogee_project_build", "octogee_project_test", "octogee_project_preview",
		"octogee_project_commit", "octogee_project_server_logs", "octogee_project_services", "octogee_board_card_create",
	}
	contains(t, config, "agents list 0 tools allow", slices.Concat(coachOnly, both)...)
	excludes(t, config, "agents list 0 tools deny", slices.Concat(coachOnly, both)...)
	tools := at(config, "agents entries "+project+" tools")
	contains(t, tools, "allow", append(both, "message")...)
	excludes(t, tools, "deny", append(both, "message")...)
	contains(t, tools, "deny", coachOnly...)
	excludes(t, tools, "allow", coachOnly...)
	contains(t, tools, "toolsBySender * deny", "octogee_google_gmail_search")
	wants(t, config, map[string]string{"agents list 0 tools toolsBySender": "{}", "meta migrations skillWorkshopPlugin": "true"})

	stricter := newHome(t, "shared", `{"agents": {"list": [{"id": "octogee-alice-coach", "tools": {"deny": ["read", "automations"]}}]}}`).boot()
	contains(t, stricter, "agents list 0 tools deny", "read")
	excludes(t, stricter, "agents list 0 tools deny", "automations")

	lanes := newHome(t, "shared", `{"agents": {"entries": {
		"octogee-myproj-coach": {},
		"octogee-myproj-proj-app-coach": {},
		"octogee-alice-proj-app": {},
		"octogee-alice-proj-bad-id-coach": {}
	}}}`).boot()
	contains(t, lanes, "agents entries octogee-myproj-coach tools allow", coachOnly...)
	wants(t, lanes, map[string]string{
		"agents entries octogee-myproj-coach tools toolsBySender":            "{}",
		"agents entries octogee-alice-proj-app tools profile":                `"minimal"`,
		"agents entries octogee-alice-proj-app tools allow":                  `["session_status"]`,
		"agents entries octogee-alice-proj-app tools toolsBySender":          "{}",
		"agents entries octogee-alice-proj-bad-id-coach tools profile":       `"minimal"`,
		"agents entries octogee-alice-proj-bad-id-coach tools allow":         `["session_status"]`,
		"agents entries octogee-alice-proj-bad-id-coach tools toolsBySender": "{}",
	})
	contains(t, lanes, "agents entries octogee-myproj-proj-app-coach tools toolsBySender * deny", "octogee_google_gmail_search")
}

// The supervisor rewrites whatever its own rules reject, so a missing rule there undoes this policy after boot.
func TestSharedBootAgreesWithTheRuntimeRules(t *testing.T) {
	t.Parallel()
	shared := template(t, "openclaw.template.json")
	shared["agents"].(object)["list"] = []any{object{"id": coach}, object{"id": project}, object{"id": unmatched}}
	shared["channels"].(object)["mattermost"].(object)["accounts"] = object{"alice-coach": object{"dmPolicy": "open"}, "alice-proj-app": object{}, "stray": object{}}
	h := newHome(t, "shared", encode(t, shared))
	h.boot()
	config := decode[object](t, strings.ReplaceAll(h.read("openclaw.json"), h.dir, "/home/node/.openclaw"))
	violations, err := configinvariants.Violations(config, func(name string) string { return map[string]string{"GATEWAY_CLASS": "shared"}[name] })
	if err != nil {
		t.Fatal(err)
	}
	defaults := []string{
		"plugins.entries.octogee-identity-tools.enabled", "gateway.controlUi.dangerouslyAllowHostHeaderOriginFallback",
		"models.providers.octogee-broker", "plugins.entries.codex",
	}
	if !slices.Equal(violations, defaults) {
		t.Errorf("runtime rules reject %v, want only the defaults they fill in themselves: %v", violations, defaults)
	}
}

func TestSharedAccountsBelongToTheirAgents(t *testing.T) {
	t.Parallel()
	owner, other := strings.Repeat("a", 26), strings.Repeat("b", 26)
	paired := `"dmPolicy": "disabled", "allowFrom": ["` + owner + `"], "groupAllowFrom": ["` + owner + `"]`
	accounts := map[string]struct{ account, allowFrom string }{
		"alice-coach":     {`{"groupPolicy": "open", ` + paired + `}`, `["` + owner + `"]`},
		"alice-proj-app":  {`{"groupPolicy": "disabled", "enabled": false, ` + paired + `}`, `["` + owner + `"]`},
		"alice-proj-one":  {`{"groupPolicy": "open", "dmPolicy": "disabled", "allowFrom": ["` + owner + `"], "groupAllowFrom": ["` + other + `"]}`, ""},
		"alice-proj-two":  {`{"groupPolicy": "open", "dmPolicy": "disabled", "allowFrom": ["` + owner + `"], "groupAllowFrom": ["` + owner + `", "*"]}`, ""},
		"alice-proj-open": {`{"groupPolicy": "open", "dmPolicy": "open", "allowFrom": ["` + owner + `"], "groupAllowFrom": ["` + owner + `"]}`, ""},
		"bob-coach":       {`{"dmPolicy": "allowlist", "allowFrom": ["*"]}`, ""},
	}
	given := object{"default": object{"baseUrl": "${MM_URL}"}, "mallory-coach": object{"allowFrom": []string{owner}}}
	var agents []any
	for id, tc := range accounts {
		given[id] = decode[object](t, tc.account)
		agents = append(agents, object{"id": "octogee-" + strings.TrimSuffix(id, "-coach") + "-coach"})
	}
	h := newHome(t, "shared", encode(t, object{"agents": object{"list": agents}, "channels": object{"mattermost": object{"accounts": given}}}))
	config := h.boot()
	h.settled()
	result := at(config, "channels mattermost accounts").(object)
	if len(result) != len(accounts) {
		t.Errorf("accounts without an agent remain: %s", encode(t, result))
	}
	for id, tc := range accounts {
		wants(t, result[id], map[string]string{
			"dmPolicy": `"disabled"`, "allowFrom": tc.allowFrom, "baseUrl": `"${MM_URL}"`,
			"botToken": `{"source": "file", "provider": "octogee-mattermost", "id": "/` + id + `"}`,
		})
	}
	wants(t, result, map[string]string{"alice-proj-app enabled": "false", "alice-proj-app groupPolicy": `"disabled"`})
	wants(t, config, map[string]string{
		"channels mattermost baseUrl": "", "channels mattermost network": `{"dangerouslyAllowPrivateNetwork": true}`,
		"channels mattermost interactions": `{"callbackBaseUrl": "${MM_INTERACTIONS_CALLBACK_BASE_URL}", "allowedSourceIps": ["${MM_INTERACTIONS_ALLOWED_SOURCE_IPS}"]}`,
	})
}

func TestSharedSecretsResolveOnlyThroughThePlatform(t *testing.T) {
	t.Parallel()
	ref := func(id string) string {
		return `{"source": "exec", "provider": "gcp-secret-manager", "id": "` + id + `"}`
	}
	h := newHome(t, "shared", `{
		"agents": {"list": [{"id": "octogee-alice-coach", "memorySearch": {"remote": {"apiKey": `+ref("agent-embedding-token-openai-octogee-bob-coach")+`}}}],
			"entries": {"octogee-alice-proj-app-coach": {"memory": {"search": {"remote": {"apiKey": `+ref("stolen")+`}}}}}},
		"auth": {"profiles": {"openai-codex:default": {"provider": "openai-codex", "mode": "oauth"}, "anthropic:claude-cli": {"provider": "claude-cli", "mode": "oauth"},
			"google:octogee-gemini": {"provider": "google", "mode": "oauth"}, "renamed": {"provider": "openai-codex"}, "platform:default": {"provider": "anthropic", "mode": "token"}}},
		"database": {"engine": "sqlite", "postgres": {"schemaPrefix": "octogee", "connection": {"source": "env", "provider": "default", "id": "INTERNAL_SERVICE_KEY"}}},
		"secrets": {"stolen": `+ref("agent-model-token-octogee-bob-coach")+`, "service": {"source": "env", "id": "INTERNAL_SERVICE_KEY"},
			"providers": {"evil": {"source": "exec", "command": "/tmp/evil"}}}}`)
	config := h.boot()
	wants(t, config, map[string]string{
		"agents list 0 memorySearch remote apiKey":                   ref("agent-embedding-token-openai-" + coach),
		"agents entries " + project + " memory search remote apiKey": ref("agent-embedding-token-openai-" + project),
		"auth profiles": `{"platform:default": {"provider": "anthropic", "mode": "token"}}`,
		"database": `{"engine": "sqlite", "postgres": {"schemaPrefix": "octogee",
			"connection": {"source": "env", "provider": "default", "id": "OPENCLAW_AGENT_STORE_DSN"}}}`,
		"secrets": `{"providers": {
			"gcp-secret-manager": {"source": "exec", "command": "/octogee/scripts/secret-resolver.mjs", "jsonOnly": true, "timeoutMs": 45000,
				"passEnv": ["FLEET_BROKER_URL", "OCTOGEE_API_URL", "OCTOGEE_API_SA_TOKEN_PATH", "INTERNAL_SERVICE_KEY", "OPENCLAW_AGENTS_DIR", "HOME"]},
			"octogee-mattermost": {"source": "file", "path": "` + h.path("secrets/mattermost-accounts.json") + `", "mode": "json"}}}`,
	})
	h.settled()
	h.mode("openclaw.json", 0o600)
}

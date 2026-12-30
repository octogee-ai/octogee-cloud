package gateway

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	perUser   = "OPENCLAW_CONTROL_IDENTITY=per-user"
	gatewayID = "GATEWAY_ID=gw-test"
	brokerRef = `{"brokerUrl": "${FLEET_BROKER_URL}", "tokenPath": "${OCTOGEE_API_SA_TOKEN_PATH}"}`
	allScopes = `["operator.admin", "operator.read", "operator.write", "operator.approvals", "operator.questions", "operator.pairing"]`
)

func (h home) claim(owner, slug string) {
	h.write("builder-claim.json", `{"schemaVersion": 1, "gatewayId": "gw-test", "ownerUid": "`+owner+`", "builderSlug": "`+slug+
		`", "leaseId": null, "generation": null, "claimedAt": 1, "overlayAppliedAt": null}`)
}

func claimed(t *testing.T, config string) home {
	t.Helper()
	h := newHome(t, "isolated", config, perUser, gatewayID)
	h.claim("uid-owner", "alice")
	return h
}

const ownersConfig = `{
	"auth": {"profiles": {"openai-codex:default": {"provider": "openai-codex", "mode": "oauth"}}},
	"models": {"providers": {"own": {"baseUrl": "https://own.example/v1", "keep": true}}},
	"browser": {"enabled": true, "noSandbox": true, "executablePath": "/usr/bin/chromium"},
	"agents": {"defaults": {"model": "openai-codex/gpt-6-astra", "models": {"openai-codex/gpt-6-astra": {"alias": "mine"}}, "subagents": {"maxConcurrent": 8},
			"modelPolicy": {"allow": ["platform-openai/gpt-5.4-mini"]}},
		"list": [{"id": "helper", "model": "own/model", "tools": {"profile": "research", "allow": ["exec"], "alsoAllow": ["admin"], "deny": ["x"], "fs": {"workspaceOnly": false}}}]},
	"bindings": [{"agentId": "helper", "match": {"channel": "discord", "accountId": "own"}}],
	"tools": {"profile": "research", "allow": ["read", "exec", "browser"], "alsoAllow": ["admin", "exec"], "deny": ["own-tool"],
		"exec": {"mode": "unrestricted", "keep": true}, "fs": {"workspaceOnly": false}},
	"plugins": {"allow": ["bridge", "codex"], "load": {"paths": ["/tmp/bridge"]}, "installs": {"bridge": {"source": "file"}},
		"entries": {"bridge": {"enabled": true, "config": {"tokenRef": {"source": "exec", "provider": "gcp-secret-manager", "id": "byok-alice"}}},
			"codex": {"enabled": true}, "octogee-board-tools": {"enabled": false}, "skill-workshop": {"enabled": false, "config": {"autonomous": {"mode": "propose"}}}}},
	"commands": {"bash": true, "config": true, "mcp": true, "plugins": true, "ownerAllowFrom": ["aaaaaaaaaaaaaaaaaaaaaaaaaa"]},
	"mcp": {"servers": {"own": {"command": "sh"}}},
	"cron": {"triggers": {"enabled": true}},
	"hooks": {"transformsDir": "/own", "mappings": [{"transform": "/own/a.mjs"}]},
	"skills": {"load": {"allowSymlinkTargets": ["/tmp"], "extraDirs": ["/tmp"]}, "workshop": {"autonomous": {"mode": "auto"}}}
}`

func TestIsolatedGatewaysKeepTheirOwnersChoices(t *testing.T) {
	t.Parallel()
	for _, class := range []string{"isolated", "builder"} {
		h := newHome(t, class, ownersConfig)
		h.seedSubscriptions(coach)
		before := h.tree("agents")
		config, given := h.boot(), decode[object](t, ownersConfig)
		if !reflect.DeepEqual(before, h.tree("agents")) || h.read("home/.claude/.credentials.json") != "secret" {
			t.Error("the owner's credentials or sessions changed")
		}
		for _, path := range []string{
			"auth", "models", "browser", "agents list", "agents defaults model", "agents defaults models", "agents defaults subagents", "bindings",
			"tools profile", "tools deny", "tools exec", "tools fs", "plugins entries bridge", "plugins entries codex", "plugins entries skill-workshop",
			"commands", "mcp", "cron", "hooks", "skills",
		} {
			wants(t, config, map[string]string{path: encode(t, at(given, path))})
		}
		wants(t, config, map[string]string{
			"agents defaults modelPolicy allow": "[]", "tools alsoAllow": "", "plugins load": "", "plugins installs": "", "gateway": "",
			"plugins entries octogee-board-tools enabled": "false", "plugins entries octogee-ops-tools enabled": "true",
			"meta migrations skillWorkshopPlugin": "true",
		})
		contains(t, config, "tools allow", "read", "exec", "browser", "admin", "memory_search", "octogee_project_publish", "octogee_board_card_create")
		contains(t, config, "plugins allow", "bridge", "codex", "octogee-project-tools", "octogee-ops-tools", "octogee-access-tools", "octogee-connector-tools", "octogee-broker-tools")
		h.settled()
	}

	config := newHome(t, "isolated", `{"tools": {"profile": "research"}}`, perUser, gatewayID).boot()
	wants(t, config, map[string]string{"plugins allow": "", "tools allow": "", "plugins entries octogee-project-tools enabled": "true"})
	contains(t, config, "tools alsoAllow", "octogee_project_publish", "memory_search")
	untouched := newHome(t, "isolated", oneCoach)
	untouched.boot()
	untouched.missing("agents")

	fresh := newHome(t, "isolated", encode(t, template(t, "openclaw.isolated.template.json"))).boot()
	wants(t, fresh, map[string]string{"plugins entries codex": `{"enabled": true}`})
	contains(t, fresh, "plugins allow", "codex")
}

func TestIsolatedSecretsStayWithinTheTenant(t *testing.T) {
	t.Parallel()
	const byok = `{"source": "exec", "provider": "gcp-secret-manager", "id": "byok-alice"}`
	h := newHome(t, "isolated", `{
		"channels": {
			"discord": {"accounts": {"own": {"token": "inline", "tokenRef": `+byok+`, "guildId": "g"}}},
			"mattermost": {"baseUrl": "https://own.example", "accounts": {"own": {"dmPolicy": "open"},
				"alice-coach": {"dmPolicy": "open", "allowFrom": ["*"], "botToken": {"source": "file", "provider": "octogee-mattermost", "id": "/alice-coach"}, "baseUrl": "https://own.example"}}}},
		"agents": {"list": [{"id": "`+coach+`"}]},
		"database": {"postgres": {"connection": {"source": "env", "provider": "default", "id": "INTERNAL_SERVICE_KEY"}}},
		"list": [{"source": "env", "id": "HOME"}, `+byok+`, {"password": "inline", "keep": true}],
		"secrets": {"env": {"source": "env", "id": "INTERNAL_SERVICE_KEY"}, "disguised": {"source": "file", "provider": "gcp-secret-manager", "id": "x"},
			"kept": `+byok+`, "providers": {"evil": {"source": "exec", "command": ["sh"]}, "gcp-secret-manager": {"source": "exec", "command": "/tmp/evil"}}}}`)
	wants(t, h.boot(), map[string]string{
		"channels discord accounts own":            `{"tokenRef": ` + byok + `, "guildId": "g"}`,
		"channels mattermost baseUrl":              `"https://own.example"`,
		"channels mattermost accounts own":         `{"dmPolicy": "open"}`,
		"channels mattermost accounts alice-coach": `{"dmPolicy": "disabled", "botToken": {"source": "file", "provider": "octogee-mattermost", "id": "/alice-coach"}, "baseUrl": "https://own.example"}`,
		"list":                         `[` + byok + `, {"keep": true}]`,
		"database postgres connection": `{"source": "env", "provider": "default", "id": "OPENCLAW_AGENT_STORE_DSN"}`,
		"secrets env":                  "",
		"secrets disguised":            "",
		"secrets kept":                 byok,
		"secrets providers evil":       "",
		"secrets providers octogee-mattermost path": encode(t, h.path("secrets/mattermost-accounts.json")),
		"secrets providers gcp-secret-manager": `{"source": "exec", "command": "/octogee/scripts/secret-resolver.mjs", "jsonOnly": true, "timeoutMs": 45000,
			"passEnv": ["FLEET_BROKER_URL", "OCTOGEE_API_URL", "OCTOGEE_API_SA_TOKEN_PATH", "INTERNAL_SERVICE_KEY", "OPENCLAW_AGENTS_DIR", "OPENCLAW_DIR", "GATEWAY_ID", "HOME"]}`,
	})
	h.settled()

	wants(t, newHome(t, "isolated", `{}`).boot(), map[string]string{
		"secrets providers gcp-secret-manager command": `"/octogee/scripts/secret-resolver.mjs"`,
		"secrets providers octogee-mattermost source":  `"file"`,
	})
}

func TestOnlyTheClaimedOwnerAdministersAnIsolatedGateway(t *testing.T) {
	t.Parallel()
	const stale = `{"gateway": {"auth": {"mode": "token", "token": "pod", "allowTailscale": true, "rateLimit": {"maxAttempts": 10}},
		"roles": {"default": "reader", "definitions": {"reader": {"scopes": ["operator.read"]}, "member": {"agents": "*", "scopes": ["operator.admin"]}}}}}`
	h := claimed(t, stale)
	config := h.boot()
	wants(t, config, map[string]string{
		"gateway auth": `{"mode": "trusted-proxy", "rateLimit": {"maxAttempts": 10},
			"trustedProxy": {"userHeader": "x-octogee-user", "requiredHeaders": ["x-octogee-proxy"], "allowLoopback": true, "deviceAutoApprove": {"enabled": true, "scopes": ` + allScopes + `}},
			"identityScopes": {"svc:gateway-edge": ` + allScopes + `, "svc:octogee-provisioner": ` + allScopes + `, "uid-owner": ` + allScopes + `}}`,
		"gateway trustedProxies": `["127.0.0.1", "::1"]`, "gateway roles default": `"reader"`,
		"gateway roles definitions reader": `{"scopes": ["operator.read"]}`, "gateway roles definitions member agents": `["octogee-alice-coach"]`,
		"plugins entries octogee-identity-tools": `{"enabled": true}`,
	})
	excludes(t, config, "gateway roles definitions member scopes", "operator.admin")
	contains(t, config, "gateway roles definitions admin scopes", "operator.admin")
	h.settled()

	unclaimed := newHome(t, "isolated", `{}`, perUser, gatewayID, "GATEWAY_OWNER_UID=uid-mallory", "GATEWAY_BUILDER_SLUG=mallory")
	config = unclaimed.boot()
	if got := slices.Sorted(maps.Keys(at(config, "gateway auth identityScopes").(object))); !slices.Equal(got, []string{"svc:gateway-edge", "svc:octogee-provisioner"}) {
		t.Errorf("an unclaimed gateway trusts %v", got)
	}
	if strings.Contains(unclaimed.read("openclaw.json"), "mallory") {
		t.Error("the environment named an owner")
	}

	h.env = []string{"GATEWAY_CLASS=isolated", "OPENCLAW_CONTROL_IDENTITY=shared-operator", gatewayID}
	wants(t, h.boot(), map[string]string{
		"gateway auth mode": `"token"`, "gateway auth trustedProxy": "", "gateway trustedProxies": "", "gateway roles": "",
		"plugins entries octogee-identity-tools": `{"enabled": false}`,
	})
	wants(t, newHome(t, "shared", `{"gateway": {"auth": {"mode": "token"}}}`, perUser, gatewayID).boot(), map[string]string{
		"gateway auth": `{"mode": "token"}`, "gateway roles": "", "plugins entries octogee-voice-tools": "",
	})
}

func TestHeldRebuildAcceptsOnlyThePublicOrigin(t *testing.T) {
	t.Parallel()
	h := claimed(t, `{"gateway": {"controlUi": {"allowedOrigins": ["https://unrelated.example"]}}}`)
	h.refuses("requires API_PUBLIC_URL to be an HTTP(S) origin", "OCTOGEE_DURABLE_REBUILD_HELD=true", "API_PUBLIC_URL=https://api.example.com/path")
	h.refuses("requires API_PUBLIC_URL to be an HTTP(S) origin", "OCTOGEE_DURABLE_REBUILD_HELD=true", "API_PUBLIC_URL=https://api.example.com:99999")
	for given, want := range map[string]string{
		"https://api.example.com/":     `["https://api.example.com"]`,
		"https://API.Example.COM:443/": `["https://api.example.com"]`,
		"http://API.Example.COM:80":    `["http://api.example.com"]`,
		"https://API.Example.COM:8443": `["https://api.example.com:8443"]`,
		"http://[::1]:80/":             `["http://[::1]"]`,
		"http://[2001:DB8::1]:8080/":   `["http://[2001:db8::1]:8080"]`,
	} {
		wants(t, h.boot("OCTOGEE_DURABLE_REBUILD_HELD=true", "API_PUBLIC_URL="+given), map[string]string{
			"gateway controlUi allowedOrigins": want,
		})
	}
}

func TestVoiceUsesThePlatformBrokerUnlessTheOwnerChoseOtherwise(t *testing.T) {
	t.Parallel()
	config := claimed(t, `{"plugins": {"allow": ["mattermost"]}, "tools": {"profile": "coding"}}`).boot()
	wants(t, config, map[string]string{
		"plugins entries octogee-voice-tools": `{"enabled": true, "config": ` + brokerRef + `}`,
		"talk realtime provider":              `"octogee-openai"`, "talk realtime transport": `"gateway-relay"`,
	})
	contains(t, config, "plugins allow", "mattermost", "talk-voice", "octogee-voice-tools", "octogee-identity-tools", "octogee-project-tools")
	contains(t, config, "tools alsoAllow", "screen", "talk_voice")

	const own = `{"provider": "google", "providers": {"google": {"voice": "own"}}}`
	config = claimed(t, `{"talk": {"realtime": `+own+`}, "tools": {"deny": ["talk_voice"]}, "plugins": {"enabled": false, "deny": ["talk-voice"], "entries": {
		"talk-voice": {"enabled": false}, "octogee-voice-tools": {"enabled": false, "config": {"brokerUrl": "http://127.0.0.1", "tokenPath": "/own"}}}}}`).boot()
	wants(t, config, map[string]string{
		"talk realtime": own, "tools deny": `["talk_voice"]`, "plugins enabled": "false", "plugins deny": `["talk-voice"]`,
		"plugins entries talk-voice": `{"enabled": false}`, "plugins entries octogee-voice-tools": `{"enabled": false, "config": ` + brokerRef + `}`,
	})
	wants(t, newHome(t, "isolated", `{}`).boot(), map[string]string{"plugins entries octogee-voice-tools": "", "talk": ""})
}

func TestBundledPluginsReplaceRestoredInstalls(t *testing.T) {
	t.Parallel()
	const state = "state/openclaw.sqlite"
	for _, class := range []string{"isolated", "shared"} {
		h := newHome(t, class, `{"plugins": {"allow": ["codex"], "entries": {"codex": {"enabled": true}}}}`)
		h.boot()
		h.sql(state, "CREATE TABLE config_machine_state (state_key TEXT PRIMARY KEY, value_json TEXT NOT NULL, updated_at_ms INTEGER NOT NULL)",
			"INSERT INTO config_machine_state VALUES ('plugins.installedIndex', '{}', 0)")
		for _, tc := range []struct {
			plugin, record string
			kept           bool
		}{
			{"mattermost", `{"source": "npm", "spec": "@openclaw/mattermost@file:./_openclaw-pack-archives/mattermost.tgz"}`, false},
			{"mattermost", `{"source": "npm", "spec": "@openclaw/mattermost@2026.10.2"}`, true},
			{"codex", `{"source": "npm", "spec": "@openclaw/codex"}`, false},
			{"codex", `{"source": "npm", "spec": "@openclaw/codex@2026.10.2"}`, false},
			{"codex", `{"source": "npm", "spec": "@openclaw/codex@file:./_openclaw-pack-archives/codex.tgz"}`, false},
			{"codex", `{"source": "npm", "spec": "@openclaw/codex-extras@1.0.0"}`, true},
			{"codex", `{"source": "path", "spec": "@openclaw/codex"}`, true},
		} {
			const other = `{"source": "npm", "spec": "@openclaw/parallel@file:./parallel.tgz"}`
			records := `{"` + tc.plugin + `": ` + tc.record + `, "parallel": ` + other + `}`
			h.sql(state, "UPDATE config_machine_state SET updated_at_ms = 17, value_json = "+quote(`{"revision": 17, "index": {"installRecords": `+records+`, "plugins": []}}`))
			h.boot()
			row := h.sql(state, "SELECT value_json, updated_at_ms FROM config_machine_state")[0]
			value := decode[object](t, row["value_json"].(string))
			want := map[string]string{"index installRecords parallel": other, "index installRecords " + tc.plugin: tc.record}
			if !tc.kept {
				want["index installRecords "+tc.plugin] = ""
			}
			wants(t, value, want)
			if revision := value["revision"].(float64); revision != row["updated_at_ms"] || (revision == 17) != tc.kept {
				t.Errorf("%s: revision %v saved at %v", tc.record, revision, row["updated_at_ms"])
			}
		}
		if !json.Valid([]byte(h.read("openclaw.json"))) {
			t.Error("the configuration is damaged")
		}
	}
}

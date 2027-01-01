package sysconfig

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"testing"
)

func shippedTemplates(t *testing.T) map[string]map[string]any {
	t.Helper()
	return map[string]map[string]any{
		"shared":   readJSONFile(t, repoTemplatePath(t, "openclaw.template.json")),
		"isolated": readJSONFile(t, repoTemplatePath(t, "openclaw.isolated.template.json")),
	}
}

func TestShippedTemplatesOnlyLeaveGatewayRulesToBoot(t *testing.T) {
	t.Parallel()
	filledAtBoot := map[string][]string{
		"shared": {
			"plugins.entries.octogee-identity-tools.enabled", "gateway.controlUi.dangerouslyAllowHostHeaderOriginFallback",
			"models.providers.octogee-broker", "tools.profile", "tools.allow", "tools.alsoAllow", "plugins.entries.codex",
		},
		"isolated": {
			"plugins.entries.octogee-identity-tools.enabled", "gateway.controlUi.allowedOrigins", "gateway.controlUi.basePath",
			"gateway.controlUi.dangerouslyAllowHostHeaderOriginFallback", "models.providers.octogee-broker",
		},
	}
	for class, template := range shippedTemplates(t) {
		if class == "shared" {
			tools := template["tools"].(map[string]any)
			tools["deny"] = append(tools["deny"].([]any), "octogee_openshell_egress_request")
		}
		env := map[string]string{"GATEWAY_CLASS": class, "GATEWAY_ID": "gw-1", "API_PUBLIC_URL": "https://api.example.test"}
		got, err := PlatformInvariantViolations(template, func(name string) string { return env[name] })
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, filledAtBoot[class]) {
			t.Errorf("%s template breaks %v, want only %v", class, got, filledAtBoot[class])
		}
		if readPath(template, "plugins.entries.codex.enabled") != (class == "isolated") {
			t.Errorf("%s template has codex %v", class, readPath(template, "plugins.entries.codex"))
		}
	}
}

func TestShippedTemplatesStartEmptyWithTheChatDefaults(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../../core/go/modelcatalog/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog []struct{ Ref, DefaultReasoningEffort string }
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	const glm = "platform-openrouter/z-ai/glm-5.2"
	var effort string
	for _, entry := range catalog {
		if entry.Ref == glm {
			effort = entry.DefaultReasoningEffort
		}
	}
	if effort == "" {
		t.Fatalf("the catalog has no default reasoning effort for %s", glm)
	}
	for class, template := range shippedTemplates(t) {
		for path, want := range map[string]any{
			"agents.entries": map[string]any{}, "channels.mattermost.accounts": map[string]any{}, "bindings": []any{},
			"channels.mattermost.defaultAccount": absentSentinel, "channels.mattermost.replyToMode": absentSentinel,
			"agents.defaults.model": absentSentinel, "agents.defaults.subagents.model": absentSentinel,
			"agents.defaults.typingMode": "instant", "agents.defaults.verboseDefault": "off",
			"logging.consoleStyle":          "json",
			"channels.mattermost.streaming": map[string]any{"preview": map[string]any{"toolProgress": true}, "progress": map[string]any{"toolProgress": true}},
			"meta.migrations": map[string]any{
				"modelPolicyAllowlist": true, "skillLibraryToolSplit": true, "skillWorkshopPlugin": true, "utilityModelSeparation": true, "webhookListeners": true,
			},
			"agents.defaults.models": map[string]any{
				"platform-openrouter/deepseek/deepseek-v4-pro": map[string]any{"alias": "deepseek"},
				glm:                           map[string]any{"alias": "glm", "params": map[string]any{"thinking": effort}},
				"anthropic/claude-sonnet-4-6": map[string]any{"alias": "sonnet", "params": map[string]any{"cacheRetention": "short"}},
				"anthropic/claude-haiku-4-5":  map[string]any{"alias": "haiku", "params": map[string]any{"cacheRetention": "short"}},
			},
		} {
			if got := readPath(template, path); !reflect.DeepEqual(got, want) {
				t.Errorf("%s template has %s = %v, want %v", class, path, got, want)
			}
		}
	}
}

func TestIsolatedTemplateKeepsTheSharedWiringWithoutTheHostFences(t *testing.T) {
	t.Parallel()
	templates := shippedTemplates(t)
	shared, isolated := templates["shared"], templates["isolated"]
	for _, path := range []string{"commands.bash", "commands.config", "commands.mcp", "commands.plugins", "commands.debug", "cron", "skills"} {
		if got := readPath(isolated, path); got != any(absentSentinel) {
			t.Errorf("isolated template keeps the Shared fence %s = %v", path, got)
		}
	}
	for path, want := range map[string]any{
		"tools": map[string]any{
			"profile": readPath(shared, "tools.profile"), "web": readPath(shared, "tools.web"), "sessions": map[string]any{"visibility": "agent"},
			"alsoAllow": slices.Concat([]any{"memory_search", "memory_get"}, readPath(shared, "tools.alsoAllow").([]any), []any{"browser"}),
		},
		"plugins.allow":                  slices.Concat(readPath(shared, "plugins.allow").([]any), []any{"codex", "browser"}),
		"plugins.entries.browser":        map[string]any{"enabled": false},
		"plugins.entries.skill-workshop": map[string]any{"enabled": true},
		"gateway.terminal":               map[string]any{"enabled": true},
		"browser": map[string]any{
			"enabled": false, "defaultProfile": "openclaw", "headless": true, "noSandbox": true, "evaluateEnabled": true, "executablePath": "/usr/bin/chromium",
		},
	} {
		if got := readPath(isolated, path); !reflect.DeepEqual(got, want) {
			t.Errorf("isolated template has %s = %v, want %v", path, got, want)
		}
	}
	for _, template := range templates {
		for _, key := range []string{"browser", "memory", "tools", "commands", "cron", "skills"} {
			delete(template, key)
		}
		delete(template["gateway"].(map[string]any), "terminal")
		plugins := template["plugins"].(map[string]any)
		delete(plugins, "allow")
		for _, id := range []string{"codex", "browser", "skill-workshop"} {
			delete(plugins["entries"].(map[string]any), id)
		}
	}
	for _, section := range slices.Sorted(maps.Keys(shared)) {
		if !jsonEqual(shared[section], isolated[section]) {
			t.Errorf("the templates differ in %s", section)
		}
	}
	if len(shared) != len(isolated) {
		t.Errorf("the isolated template has sections %v", slices.Sorted(maps.Keys(isolated)))
	}
}

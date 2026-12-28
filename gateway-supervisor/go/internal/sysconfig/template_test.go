package sysconfig

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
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
	raw, err := os.ReadFile("../../../../core/go/modelcatalog/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var catalog []struct{ Ref, DefaultReasoningEffort string }
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	efforts := map[string]string{}
	for _, entry := range catalog {
		efforts[entry.Ref] = entry.DefaultReasoningEffort
	}
	for class, template := range shippedTemplates(t) {
		for path, want := range map[string]any{
			"agents.entries": map[string]any{}, "channels.mattermost.accounts": map[string]any{}, "bindings": []any{},
			"channels.mattermost.defaultAccount": absentSentinel, "channels.mattermost.replyToMode": absentSentinel,
			"agents.defaults.model": absentSentinel, "agents.defaults.subagents.model": absentSentinel,
			"agents.defaults.typingMode": "instant", "agents.defaults.verboseDefault": "off",
			"channels.mattermost.streaming.preview.toolProgress": true, "channels.mattermost.streaming.progress.toolProgress": true,
		} {
			if got := readPath(template, path); !reflect.DeepEqual(got, want) {
				t.Errorf("%s template has %s = %v, want %v", class, path, got, want)
			}
		}
		aliases := map[string]string{}
		for ref, entry := range readPath(template, "agents.defaults.models").(map[string]any) {
			aliases[entry.(map[string]any)["alias"].(string)] = ref
			if !strings.HasPrefix(ref, "platform-") {
				continue
			}
			effort, listed := efforts[ref]
			if !listed {
				t.Errorf("%s template offers %s, which the catalog does not have", class, ref)
			}
			if params, _ := entry.(map[string]any)["params"].(map[string]any); params["thinking"] != nil && params["thinking"] != effort {
				t.Errorf("%s template sets %s to %v thinking, the catalog to %q", class, ref, params["thinking"], effort)
			}
		}
		if got := slices.Sorted(maps.Keys(aliases)); !slices.Equal(got, []string{"deepseek", "glm", "haiku", "sonnet"}) {
			t.Errorf("%s template has model aliases %v", class, got)
		}
	}
}

func TestIsolatedTemplateKeepsTheSharedWiringWithoutTheHostFences(t *testing.T) {
	templates := shippedTemplates(t)
	shared, isolated := templates["shared"], templates["isolated"]
	for _, path := range []string{"tools.elevated", "tools.fs", "tools.deny", "tools.exec", "tools.subagents", "commands.bash", "commands.config", "commands.mcp", "commands.plugins", "commands.debug", "cron", "skills"} {
		if got := readPath(isolated, path); got != any(absentSentinel) {
			t.Errorf("isolated template keeps the Shared fence %s = %v", path, got)
		}
	}
	for path, want := range map[string]any{"gateway.terminal.enabled": true, "tools.sessions.visibility": "agent", "browser.enabled": false, "plugins.entries.browser.enabled": false} {
		if got := readPath(isolated, path); got != want {
			t.Errorf("isolated template has %s = %v, want %v", path, got, want)
		}
	}
	for _, list := range []string{"plugins.allow", "tools.alsoAllow"} {
		allowed := readPath(isolated, list).([]any)
		for _, name := range readPath(shared, list).([]any) {
			if !slices.Contains(allowed, name) {
				t.Errorf("isolated template lacks %v in %s", name, list)
			}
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

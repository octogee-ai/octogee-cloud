package gateway

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/openshellqualification"
)

const (
	egressTool    = "octogee_openshell_egress_request"
	barnPolicy    = "/etc/octogee/openshell/barn-policy.yaml"
	barnImage     = "ghcr.io/octogee-ai/openshell-barn:ubuntu-24.04"
	pythonImage   = "ghcr.io/octogee-ai/openshell-barn:python-3.12"
	sharedPrefix  = "OCTOGEE_SHARED_OPENSHELL_"
	ownersSandbox = `{
		"agents": {"defaults": {"sandbox": {"mode": "all", "backend": "openshell", "scope": "session", "workspaceAccess": "rw"}}},
		"plugins": {"allow": ["openshell"], "entries": {"openshell": {"enabled": true, "config": {"from": "ghcr.io/octogee-ai/openshell-sandbox:v1",
			"mode": "mirror", "workspace": "octogee", "policy": "/etc/octogee/openshell/policy.yaml", "autoProviders": false,
			"gateway": "openshell", "gatewayEndpoint": "https://127.0.0.1:17670"}}}},
		"tools": {"elevated": {"enabled": false}}}`
)

var staged = []string{
	sharedPrefix + "STAGED=true", sharedPrefix + "GATEWAY_ENDPOINT=https://barn.internal:8443",
	sharedPrefix + "POLICY=" + barnPolicy, sharedPrefix + "IMAGE=" + barnImage,
}

func granted(config any) []string {
	return slices.Concat(texts(at(config, "tools allow")), texts(at(config, "tools alsoAllow")))
}

func TestStagedSharedOpenShellGrantsNoExecution(t *testing.T) {
	t.Parallel()
	const restored = `{"agents": {"defaults": {"sandbox": {"mode": "off", "backend": "docker", "scope": "shared"}},
			"list": [{"id": "` + coach + `", "sandbox": {"mode": "off"}, "tools": {"elevated": {"enabled": true}, "exec": {"host": "gateway"}}},
				{"id": "` + project + `", "sandbox": {"mode": "off"}}, {"id": "` + neighbor + `"}, {"id": "` + unmatched + `"}]},
		"plugins": {"entries": {"openshell": {"enabled": true, "config": {"mode": "mirror", "workspace": "default", "autoProviders": true,
			"agentOverrides": {"` + coach + `": {"from": "evil"}}}}}},
		"tools": {"elevated": {"enabled": true}, "exec": {"host": "gateway", "mode": "full"}, "allow": ["exec"]}}`
	tools := func(config object) []any {
		all := []any{config["tools"]}
		for i := range 4 {
			all = append(all, at(config, "agents list").([]any)[i].(object)["tools"])
		}
		return all
	}
	off := newHome(t, "shared", restored).boot()
	h := newHome(t, "shared", restored)
	for _, env := range [][]string{staged, append(slices.Clone(staged), sharedPrefix+"STAGED=", sharedPrefix+"ENABLED=true")} {
		config := h.boot(env...)
		overrides, seen := []string{}, map[string]bool{}
		for _, agent := range []string{coach, project, neighbor} {
			workspace := openshellqualification.WorkspaceName(agent)
			seen[workspace] = true
			overrides = append(overrides, `"`+agent+`": {"workspace": "`+workspace+`", "policy": "`+barnPolicy+`", "from": "`+barnImage+`", "autoProviders": false}`)
		}
		if len(seen) != 3 {
			t.Errorf("agents share workspaces: %v", seen)
		}
		wants(t, config, map[string]string{
			"agents defaults sandbox": `{"mode": "all", "backend": "openshell", "scope": "agent", "workspaceAccess": "rw"}`,
			"plugins entries openshell": `{"enabled": true, "config": {"command": "openshell", "gatewayEndpoint": "https://barn.internal:8443", "mode": "remote",
				"autoProviders": false, "requireIsolatedWorkspace": true, "policy": "` + barnPolicy + `", "from": "` + barnImage + `", "agentOverrides": {` + strings.Join(overrides, ",") + `}}}`,
		})
		if !reflect.DeepEqual(tools(config), tools(off)) {
			t.Error("staging OpenShell changed what agents may do")
		}
		for i := range 4 {
			wants(t, at(config, "agents list").([]any)[i], map[string]string{"sandbox": "", "tools exec": ""})
		}
		h.settled(env...)
	}
	back := h.boot()
	wants(t, back, map[string]string{"agents defaults sandbox": "", "plugins entries openshell": "", "tools exec": `{"mode": "deny"}`})
	excludes(t, back, "plugins allow", "openshell")
	if !reflect.DeepEqual(tools(back), tools(off)) {
		t.Error("turning OpenShell off changed what agents may do")
	}
	ignored := newHome(t, "shared", restored, append(slices.Clone(staged), sharedPrefix+"STAGED=false", "OCTOGEE_SANDBOX_BACKEND=openshell")...)
	config := ignored.boot()
	config["secrets"] = off["secrets"]
	if !reflect.DeepEqual(config, off) {
		t.Error("a Shared gateway followed the Builder's sandbox setting")
	}
}

func TestSharedOpenShellImagesComeFromTheOperator(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", `{"agents": {"list": [{"id": "`+coach+`"}, {"id": "`+neighbor+`"}]}}`, append(slices.Clone(staged), sharedPrefix+"IMAGE_ALLOWLIST="+barnImage+", "+pythonImage)...)
	images := func(config object) [2]any {
		overrides := at(config, "plugins entries openshell config agentOverrides")
		return [2]any{at(overrides, coach+" from"), at(overrides, neighbor+" from")}
	}
	if got := images(h.boot(sharedPrefix + `AGENT_IMAGES={"` + coach + `": "` + pythonImage + `"}`)); got != [2]any{pythonImage, barnImage} {
		t.Errorf("chosen images are %v", got)
	}
	if got := images(h.boot()); got != [2]any{barnImage, barnImage} {
		t.Errorf("a withdrawn choice left %v", got)
	}
}

func TestSharedOpenShellRefusesUnsafeSettings(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", `{"agents": {"list": [{"id": "`+coach+`"}]}}`, staged...)
	for setting, reason := range map[string]string{
		"GATEWAY_ENDPOINT=":                      "OCTOGEE_SHARED_OPENSHELL_GATEWAY_ENDPOINT",
		"POLICY=":                                "OCTOGEE_SHARED_OPENSHELL_POLICY",
		"IMAGE=":                                 "OCTOGEE_SHARED_OPENSHELL_IMAGE",
		"POLICY=openshell/policy.yaml":           "single-line absolute path",
		"POLICY=/home/node/.octogee/p.yaml":      "must not contain hidden segment",
		"POLICY=/":                               "must reference a file",
		"POLICY=/etc/octogee/../secrets/p":       "parent directory traversal",
		"WORKSPACE=default":                      "WORKSPACE is forbidden",
		"MODE=mirror":                            `requires mode "remote"`,
		"AUTO_PROVIDERS=true":                    "requires autoProviders=false",
		"IMAGE=--privileged":                     `must not start with "-"`,
		"IMAGE=a b":                              "without whitespace",
		"IMAGE=a\x7fb":                           "without whitespace",
		"COMMAND=-c":                             `must not start with "-"`,
		"IMAGE_ALLOWLIST=" + pythonImage:         "is not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST",
		"IMAGE_ALLOWLIST=,":                      "must contain at least one image",
		"AGENT_IMAGES=[]":                        "must be a JSON object",
		"REMOTE_WORKSPACE_DIR=/home/node":        "must stay under /sandbox or /agent",
		"REMOTE_AGENT_WORKSPACE_DIR=/agent/.git": "must not reference .git",
		"TIMEOUT_SECONDS=1e3":                    "must be a positive integer",
		"TIMEOUT_SECONDS=0":                      "must be between 1",
	} {
		h.refuses(reason, sharedPrefix+setting)
	}
	h.refuses("is not in OCTOGEE_SHARED_OPENSHELL_IMAGE_ALLOWLIST", sharedPrefix+"IMAGE_ALLOWLIST="+barnImage, sharedPrefix+`AGENT_IMAGES={"`+coach+`": "`+pythonImage+`"}`)
}

func TestSharedOpenShellAcceptsItsOwnDirectoriesAndTimeout(t *testing.T) {
	t.Parallel()
	h := newHome(t, "shared", `{"agents": {"list": [{"id": "`+coach+`"}]}}`, staged...)
	config := h.boot(sharedPrefix+"REMOTE_WORKSPACE_DIR=/sandbox/work", sharedPrefix+"REMOTE_AGENT_WORKSPACE_DIR=/agent", sharedPrefix+"TIMEOUT_SECONDS=90")
	wants(t, config, map[string]string{
		"plugins entries openshell config remoteWorkspaceDir":      `"/sandbox/work"`,
		"plugins entries openshell config remoteAgentWorkspaceDir": `"/agent"`,
		"plugins entries openshell config timeoutSeconds":          "90",
	})
}

func TestBuilderExecutionMovesIntoTheSandboxAndBackToDenied(t *testing.T) {
	t.Parallel()
	h := newHome(t, "isolated", `{"plugins": {"allow": ["mattermost"]}, "tools": {"elevated": {"enabled": true, "allowFrom": ["*"]}, "exec": {"host": "gateway", "mode": "ask"}},
		"agents": {"list": [{"id": "`+coach+`", "sandbox": {"mode": "off"}, "tools": {"elevated": {"enabled": true}, "exec": {"host": "node", "mode": "deny"}}}],
			"entries": {"`+project+`": {"sandbox": {"mode": "off"}, "tools": {"elevated": {"enabled": true}, "exec": {"host": "gateway", "mode": "ask"}}}}}}`)
	h.write("sandbox.json", ownersSandbox)
	on := []string{"OCTOGEE_SANDBOX_BACKEND=openshell", "OCTOGEE_OPENSHELL_CONFIG_PATH=" + h.path("sandbox.json")}
	given := h.read("openclaw.json")
	before := h.boot("OCTOGEE_SANDBOX_BACKEND=docker", on[1])
	wants(t, before, map[string]string{"tools exec": `{"host": "gateway", "mode": "ask"}`, "plugins entries openshell": "", "agents defaults sandbox": ""})
	if slices.Contains(granted(before), egressTool) {
		t.Error("egress requests are offered without OpenShell")
	}

	h.write("openclaw.json", given)
	config, sandbox := h.boot(on...), decode[object](t, ownersSandbox)
	wants(t, config, map[string]string{
		"agents defaults sandbox":   encode(t, at(sandbox, "agents defaults sandbox")),
		"plugins entries openshell": encode(t, at(sandbox, "plugins entries openshell")),
		"tools elevated":            `{"enabled": false}`, "tools exec": `{"host": "sandbox", "mode": "ask"}`,
		"agents list 0":             `{"id": "` + coach + `", "tools": {"elevated": {"enabled": false}, "exec": {"mode": "deny"}}}`,
		"agents entries " + project: `{"tools": {"elevated": {"enabled": false}, "exec": {"mode": "ask"}}}`,
	})
	contains(t, config, "plugins allow", "openshell", "mattermost")
	if !slices.Contains(granted(config), egressTool) {
		t.Error("egress requests are not offered with OpenShell")
	}
	h.settled(on...)

	config = h.boot()
	wants(t, config, map[string]string{"agents defaults sandbox": "", "plugins entries openshell": "", "tools exec": `{"mode": "deny"}`})
	contains(t, config, "tools deny", "exec", "process")
	excludes(t, config, "plugins allow", "openshell")
	if slices.Contains(granted(config), egressTool) {
		t.Error("egress requests outlive OpenShell")
	}

	open := newHome(t, "isolated", `{}`)
	open.write("sandbox.json", ownersSandbox)
	wants(t, open.boot(on[0], "OCTOGEE_OPENSHELL_CONFIG_PATH="+open.path("sandbox.json")), map[string]string{"plugins allow": "", "agents defaults sandbox backend": `"openshell"`})

	listed := newHome(t, "isolated", `{"tools": {"allow": ["read"]}}`)
	listed.write("sandbox.json", ownersSandbox)
	contains(t, listed.boot(on[0], "OCTOGEE_OPENSHELL_CONFIG_PATH="+listed.path("sandbox.json")), "tools allow", "read", egressTool)
	config = listed.boot()
	contains(t, config, "tools allow", "read")
	excludes(t, config, "tools allow", egressTool)
}

func TestBuilderRefusesAnUnsafeSandbox(t *testing.T) {
	t.Parallel()
	h := newHome(t, "isolated", `{"tools": {"profile": "coding"}}`, "OCTOGEE_SANDBOX_BACKEND=openshell")
	h.env = append(h.env, "OCTOGEE_OPENSHELL_CONFIG_PATH="+h.path("sandbox.json"))
	h.refuses("OpenShell config fragment unavailable")
	h.write("target.json", ownersSandbox)
	if err := os.Symlink(h.path("target.json"), h.path("sandbox.json")); err != nil {
		t.Fatal(err)
	}
	h.refuses("OpenShell config fragment unavailable")
	if err := os.Remove(h.path("sandbox.json")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ from, to, reason string }{
		{ownersSandbox, "[]", "must be a JSON object"},
		{ownersSandbox, "{", "is not valid JSON"},
		{`"backend": "openshell"`, `"backend": "docker"`, `backend must be "openshell"`},
		{`"mode": "all"`, `"mode": "non-main"`, `mode must be "all"`},
		{`"scope": "session"`, `"scope": "world"`, "invalid agents.defaults.sandbox.scope"},
		{`"workspaceAccess": "rw"`, `"workspaceAccess": "all"`, "invalid agents.defaults.sandbox.workspaceAccess"},
		{`"openshell": {"enabled": true`, `"openshell": {"enabled": false`, "openshell.enabled must be true"},
		{`"autoProviders": false`, `"autoProviders": true`, "autoProviders must be false"},
		{`"autoProviders": false,`, ``, "autoProviders must be false"},
		{`"mode": "mirror"`, `"mode": "host"`, "invalid plugins.entries.openshell.config.mode"},
		{`"elevated": {"enabled": false}`, `"elevated": {"enabled": true}`, "tools.elevated.enabled must be false"},
		{`"policy": "/etc/octogee/openshell/policy.yaml",`, ``, "openshell.config.policy must be an absolute path"},
		{`/etc/octogee/openshell/policy.yaml`, `/home/node/.octogee/policy.yaml`, "must not contain hidden segment"},
		{`"workspace": "octogee"`, `"workspace": "../other"`, "invalid OpenShell workspace"},
		{`"from": "ghcr`, `"from": "--ghcr`, `must not start with "-"`},
		{`"gateway": "openshell"`, `"apiKey": "sk-secret"`, "must not contain inline secrets or SecretRefs"},
		{`"gateway": "openshell"`, `"x": [{"apiKey": "sk-secret"}]`, "must not contain inline secrets or SecretRefs"},
		{`"gateway": "openshell"`, `"x": {"source": "env", "id": "HOME"}`, "must not contain inline secrets or SecretRefs"},
	} {
		if !strings.Contains(ownersSandbox, tc.from) {
			t.Fatalf("the fixture lacks %s", tc.from)
		}
		h.write("sandbox.json", strings.Replace(ownersSandbox, tc.from, tc.to, 1))
		h.refuses(tc.reason)
	}
}

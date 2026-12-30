package gateway

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type tree map[string]string

// with returns a changed copy. A file set to "-" is left out.
func (files tree) with(changes tree) tree {
	changed := maps.Clone(files)
	maps.Copy(changed, changes)
	return changed
}

// put writes the files below a fresh directory. Content that starts with #! becomes executable.
func (files tree) put(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		if content == "-" {
			continue
		}
		path, mode := filepath.Join(root, name), os.FileMode(0o644)
		if strings.HasPrefix(content, "#!") {
			mode = 0o755
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "/") {
			err = os.MkdirAll(path, 0o755)
		} else {
			err = os.WriteFile(path, []byte(content), mode)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func node(t *testing.T, script string, args ...string) scripttest.Result {
	t.Helper()
	return scripttest.Script{Path: "gateway/" + script, Args: args}.Run(t)
}

func TestRuntimeImageGate(t *testing.T) {
	t.Parallel()
	const program = "#!/bin/sh\n"
	const aotBundled = "aot/runtime/dist/extensions/"
	plugins := func(root string) tree {
		return tree{root + "mattermost/package.json": "{}", root + "codex/package.json": "{}", root + "parallel/package.json": "{}", root + "openshell/package.json": "{}"}
	}
	shared := plugins(aotBundled).with(tree{
		"deps/": "", "global/": "", "octogee/": "", "bin/openshell": program,
		"aot/openclaw": program, "aot/manifest.json": `{"mode": "aot"}`,
	})
	builder := shared.with(tree{
		"global/@anthropic-ai/claude-code/package.json": "{}", "global/@openai/codex/package.json": "{}",
		"bin/claude": program, "bin/codex": program, "chromium": program, "gh": program, "lock.json": "lock", "groups.json": "groups",
	})
	staged := func(name string) tree { return tree{"deps/projects/x/node_modules/@openclaw/" + name + "/": ""} }

	for name, tc := range map[string]struct {
		profile string
		files   tree
		env     map[string]string
		refusal string
	}{
		"Shared":                          {"gateway", shared, nil, ""},
		"Builder":                         {"isolated", builder, nil, ""},
		"unknown profile":                 {"builder", shared, nil, "unknown image profile"},
		"no dependency root":              {"gateway", shared.with(tree{"deps/": "-"}), nil, "dependency root is absent"},
		"no Mattermost":                   {"gateway", shared.with(tree{aotBundled + "mattermost/package.json": "-"}), nil, "Mattermost is not bundled"},
		"no Codex":                        {"gateway", shared.with(tree{aotBundled + "codex/package.json": "-"}), nil, "Codex is not bundled"},
		"no Parallel":                     {"gateway", shared.with(tree{aotBundled + "parallel/package.json": "-"}), nil, "Parallel is not bundled"},
		"no OpenShell plugin":             {"gateway", shared.with(tree{aotBundled + "openshell/package.json": "-"}), nil, "OpenShell is not bundled"},
		"second Mattermost":               {"gateway", shared.with(staged("mattermost")), nil, "@openclaw/mattermost must not be staged"},
		"second Codex":                    {"gateway", shared.with(staged("codex")), nil, "@openclaw/codex must not be staged"},
		"second Parallel":                 {"gateway", shared.with(staged("parallel-plugin")), nil, "@openclaw/parallel-plugin must not be staged"},
		"second OpenShell":                {"gateway", shared.with(staged("openshell")), nil, "@openclaw/openshell must not be staged"},
		"no openshell command":            {"gateway", shared.with(tree{"bin/openshell": "-"}), nil, "openshell is not executable"},
		"broken openshell command":        {"gateway", shared.with(tree{"bin/openshell": "#!/bin/sh\nexit 1\n"}), nil, "openshell --version failed"},
		"npm Chromium":                    {"gateway", shared.with(tree{"global/@sparticuz/chromium/": ""}), nil, "@sparticuz/chromium must not be installed"},
		"Shared with Claude":              {"gateway", shared.with(tree{"bin/claude": program}), nil, "Shared gateway image must not ship"},
		"Shared with Codex":               {"gateway", shared.with(tree{"bin/codex": program}), nil, "Shared gateway image must not ship"},
		"Shared with Chromium":            {"gateway", shared.with(tree{"chromium": program}), nil, "Shared gateway image must not ship"},
		"compiled runtime not executable": {"gateway", shared.with(tree{"aot/openclaw": "x"}), nil, "AOT binary is not executable"},
		"compiled runtime unlabelled":     {"gateway", shared.with(tree{"aot/manifest.json": "-"}), nil, "manifest.json is absent"},
		"compiled runtime mislabelled":    {"gateway", shared.with(tree{"aot/manifest.json": `{"mode": "jit"}`}), nil, "does not declare mode=aot"},
		"two runtimes":                    {"gateway", shared.with(tree{"global/openclaw/": ""}), nil, "must not coexist"},
		"shipped /octogee/node_modules":   {"gateway", shared.with(tree{"octogee/node_modules/": ""}), nil, "must not ship"},
		"shipped /octogee/core":           {"gateway", shared.with(tree{"octogee/core/": ""}), nil, "must not ship"},
		"Builder without Claude package":  {"isolated", builder.with(tree{"global/@anthropic-ai/claude-code/package.json": "-"}), nil, "claude-code is absent"},
		"Builder without Codex package":   {"isolated", builder.with(tree{"global/@openai/codex/package.json": "-"}), nil, "@openai/codex is absent"},
		"Builder without claude":          {"isolated", builder.with(tree{"bin/claude": "-"}), nil, "claude is not executable"},
		"Builder without codex":           {"isolated", builder.with(tree{"bin/codex": "-"}), nil, "codex is not executable"},
		"Builder with a broken claude":    {"isolated", builder.with(tree{"bin/claude": "#!/bin/sh\nexit 1\n"}), nil, "claude --version failed"},
		"Builder with a broken codex":     {"isolated", builder.with(tree{"bin/codex": "#!/bin/sh\nexit 1\n"}), nil, "codex --version failed"},
		"Builder without Chromium":        {"isolated", builder.with(tree{"chromium": "-"}), nil, "chromium is not executable"},
		"Builder without gh":              {"isolated", builder.with(tree{"gh": "-"}), nil, "gh is not executable"},
		"Builder without a lock digest":   {"isolated", builder, map[string]string{"OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256": ""}, "OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256 is unset"},
		"Builder with another lock":       {"isolated", builder.with(tree{"lock.json": "other"}), nil, "toolchain lock does not match"},
		"Builder with other tool groups":  {"isolated", builder.with(tree{"groups.json": "other"}), nil, "tool groups do not match"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := tc.files.put(t)
			env := map[string]string{
				"OPENCLAW_RUNTIME_DEPS_ROOT": root + "/deps", "NPM_GLOBAL_ROOT": root + "/global", "OPENCLAW_AOT_ROOT": root + "/aot",
				"OCTOGEE_ROOT":         root + "/octogee",
				"OCTOGEE_TOOL_BIN_DIR": root + "/bin", "OCTOGEE_CHROMIUM_BIN": root + "/chromium", "OCTOGEE_GH_BIN": root + "/gh",
				"OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256":       fmt.Sprintf("%x", sha256.Sum256([]byte("lock"))),
				"OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH": root + "/lock.json",
				"OCTOGEE_BUILDER_TOOL_GROUPS_SHA256":          fmt.Sprintf("%x", sha256.Sum256([]byte("groups"))),
				"OCTOGEE_BUILDER_TOOL_GROUPS_PATH":            root + "/groups.json",
			}
			maps.Copy(env, tc.env)
			result := scripttest.Script{Path: "gateway/verify-runtime-image.sh", Args: []string{tc.profile}, Env: env,
				Tools: map[string]func(scripttest.Call) scripttest.Reply{"pgrep": func(scripttest.Call) scripttest.Reply { return scripttest.Out("") }}}.Run(t)
			if tc.refusal != "" {
				result.Refused(t, "FATAL: ", tc.refusal)
			} else if result.Succeeded(t); !strings.Contains(result.Stdout, "PASS ("+tc.profile+")") {
				t.Error(result.Output())
			}
		})
	}

	root := builder.put(t)
	leak := builder.with(tree{"gh": "#!/bin/sh\necho 41 >> '" + root + "/buses'\n"}).put(t)
	env := map[string]string{
		"OPENCLAW_RUNTIME_DEPS_ROOT": leak + "/deps", "NPM_GLOBAL_ROOT": leak + "/global", "OPENCLAW_AOT_ROOT": leak + "/aot",
		"OCTOGEE_ROOT":         leak + "/octogee",
		"OCTOGEE_TOOL_BIN_DIR": leak + "/bin", "OCTOGEE_CHROMIUM_BIN": leak + "/chromium", "OCTOGEE_GH_BIN": leak + "/gh",
	}
	scripttest.Script{Path: "gateway/verify-runtime-image.sh", Args: []string{"isolated"}, Env: env, Tools: map[string]func(scripttest.Call) scripttest.Reply{
		"pgrep": func(scripttest.Call) scripttest.Reply {
			running, _ := os.ReadFile(root + "/buses")
			return scripttest.Out(string(running))
		},
	}}.Run(t).Refused(t, "gh auth token leaves dbus-daemon processes behind (0 before three runs, 3 after)")
}

func TestRuntimePluginGate(t *testing.T) {
	t.Parallel()
	bundled := tree{"deps/": "", "extensions/mattermost/package.json": "{}", "extensions/parallel/package.json": "{}", "extensions/codex/package.json": "{}"}
	check := func(files tree, args ...string) scripttest.Result {
		root := files.put(t)
		return scripttest.Script{Path: "gateway/verify-openclaw-runtime-deps.sh", Args: args, Env: map[string]string{
			"OPENCLAW_RUNTIME_DEPS_ROOT": root + "/deps", "OPENCLAW_BUNDLED_PLUGIN_ROOT": root + "/extensions",
		}}.Run(t)
	}
	check(bundled).Succeeded(t)
	check(bundled.with(tree{"extensions/codex/package.json": "-"}), "mattermost,parallel-plugin").Succeeded(t)
	check(bundled.with(tree{"extensions/codex/package.json": "-", "deps/a/node_modules/@openclaw/codex/package.json": "{}"})).Succeeded(t)
	for plugin, name := range map[string]string{"mattermost": "mattermost", "parallel": "parallel-plugin", "codex": "codex"} {
		check(bundled.with(tree{"extensions/" + plugin + "/package.json": "-"})).Refused(t, "@openclaw/"+name+" is absent")
	}
	check(bundled, "mattermost,,codex").Refused(t, "package list is invalid")
	check(bundled.with(tree{"deps/": "-"})).Refused(t, "dependency root is absent")
}

func TestBundledPluginsMustMatchTheirVendoredSource(t *testing.T) {
	t.Parallel()
	for _, plugin := range []struct{ id, name, script, manifest string }{
		{"codex", "@openclaw/codex", "verify-codex-source-match.mjs", `{"id": "codex"}`},
		{"parallel", "@openclaw/parallel-plugin", "verify-parallel-source-match.mjs", `{"id": "parallel", "contracts": {"webSearchProviders": ["parallel-free"]}}`},
	} {
		t.Run(plugin.id, func(t *testing.T) {
			t.Parallel()
			installed := "host/dist/extensions/" + plugin.id + "/"
			good := tree{"host/package.json": `{"name": "openclaw", "version": "2026.9.5"}`, "elsewhere/index.js": ""}
			for _, root := range []string{"vendored/", installed} {
				maps.Copy(good, tree{
					root + "package.json": `{"name": "` + plugin.name + `", "version": "2026.9.5"}`, root + "openclaw.plugin.json": plugin.manifest,
					root + "dist/index.js": "export {}", root + "dist/nested/data.bin": "asset",
				})
			}
			if plugin.id == "parallel" {
				good[installed+"package.json"] = `{"name": "` + plugin.name + `", "version": "2026.9.5", "openclaw": {"build": {"bundledDist": true}}}`
			}
			check := func(files tree, change func(report object, root string)) scripttest.Result {
				t.Helper()
				root := files.put(t)
				report := object{"id": plugin.id, "origin": "bundled", "trust": object{"reason": "bundled", "origin": "bundled"},
					"rootDir": filepath.Join(root, installed), "source": filepath.Join(root, installed, "dist/index.js")}
				if change != nil {
					change(report, root)
				}
				found := filepath.Join(root, "report.json")
				if err := os.WriteFile(found, []byte(encode(t, object{"plugin": report, "plugins": []any{report}})), 0o600); err != nil {
					t.Fatal(err)
				}
				return node(t, plugin.script, root+"/vendored", root+"/host", found)
			}
			check(good, nil).Succeeded(t)
			for reason, changes := range map[string]tree{
				"dist/index.js: content differs":                   {installed + "dist/index.js": "changed"},
				"dist/nested/data.bin: missing from the installed": {installed + "dist/nested/data.bin": "-"},
				"dist/extra.js: missing from the vendored":         {installed + "dist/extra.js": "added"},
				"openclaw.plugin.json: content differs":            {"vendored/openclaw.plugin.json": "{}"},
				"identity/version does not match":                  {"host/package.json": `{"name": "openclaw", "version": "2026.9.6"}`},
				"package.json: content differs":                    {installed + "package.json": `{"name": "` + plugin.name + `", "openclaw": {"build": {"bundledDist": true}}, "scripts": {}}`},
				"has no dist modules":                              {"vendored/dist/index.js": "-"},
			} {
				check(good.with(changes), nil).Refused(t, reason)
			}
			check(good, func(report object, _ string) { report["origin"] = "global" }).Refused(t, "expected bundled")
			check(good, func(report object, root string) { report["rootDir"] = root + "/elsewhere" }).Refused(t, "outside the expected bundled package")
			check(good, func(report object, root string) { report["source"] = root + "/elsewhere/index.js" }).Refused(t, "outside the expected bundled package")
			check(good, func(_ object, root string) {
				directory := filepath.Join(root, installed)
				if err := os.Rename(directory, root+"/moved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(root+"/moved", directory); err != nil {
					t.Fatal(err)
				}
			}).Refused(t, "not physically contained")
			check(good, func(_ object, root string) {
				file := filepath.Join(root, installed, "dist/nested/data.bin")
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(root+"/vendored/dist/nested/data.bin", file); err != nil {
					t.Fatal(err)
				}
			}).Refused(t, "ELOOP")
			switch plugin.id {
			case "codex":
				check(good, func(report object, _ string) { report["trust"] = object{"reason": "allowlist", "origin": "bundled"} }).Refused(t, "expected bundled Codex")
			case "parallel":
				check(good, func(report object, _ string) { report["id"] = "other" }).Refused(t, "missing from fresh-state plugin discovery")
				check(good.with(tree{installed + "package.json": good["vendored/package.json"]}), nil).Refused(t, "bundled distribution ownership is missing")
				check(good.with(tree{installed + "openclaw.plugin.json": `{"id": "parallel"}`}), nil).Refused(t, "keyless search provider contract is missing")
			}
		})
	}
}

func TestCodexNativeHookGateLoadsEveryConsumer(t *testing.T) {
	t.Parallel()
	const relay = "openclaw/plugin-sdk/native-hook-relay-runtime"
	check := func(files tree) scripttest.Result {
		return node(t, "verify-codex-native-hook-runtime.mjs", files.with(tree{"package.json": `{"type": "module"}`}).put(t)+"/package.json")
	}
	host := tree{
		"node_modules/openclaw/package.json": `{"name": "openclaw", "exports": {"./plugin-sdk/native-hook-relay-runtime": "./relay.js"}, "type": "module"}`,
		"node_modules/openclaw/relay.js":     "export const relay = 1;",
		"dist/deep/consumer.js":              `import { relay } from "` + relay + `"; if (!relay) throw new Error();`,
	}
	check(host).Succeeded(t)
	check(host.with(tree{"dist/deep/consumer.js": "export {}"})).Refused(t, "relay consumer is absent")
	check(host.with(tree{"dist/second.js": `import { gone } from "` + relay + `"; gone();`})).Refused(t, "gone")
}

func TestComputerSkillsMatchTheInstalledDriver(t *testing.T) {
	t.Parallel()
	source := scripttest.Path("gateway/cua-skills")
	version := at(decode[any](t, string(must(os.ReadFile(source+"/provenance.json"))(t))), "driverVersion").(string)
	architecture := map[string]string{"amd64": "x64"}[runtime.GOARCH]
	if architecture == "" {
		architecture = runtime.GOARCH
	}
	native := "@trycua/cua-driver-linux-" + architecture + "-gnu"
	installed := func(native, sdk, plugin string) tree {
		return tree{
			native: `{"version": "` + version + `"}`, sdk: `{"version": "` + version + `"}`,
			"dist/extensions/cua-computer/package.json": `{"dependencies": {"@trycua/cua-driver": "` + plugin + `"}}`,
		}
	}
	npm := installed("node_modules/"+native+"/package.json", "node_modules/@trycua/cua-driver/package.json", version)
	compiled := installed("native/"+strings.Replace(native, "/", "+", 1)+"@1/"+native+"/package.json", "native/@trycua+cua-driver@1/@trycua/cua-driver/package.json", version)
	for _, files := range []tree{npm, compiled} {
		destination := t.TempDir()
		node(t, "install-cua-skills.mjs", files.put(t), source, destination).Succeeded(t)
		if !strings.Contains(string(must(os.ReadFile(destination+"/cua-driver/SKILL.md"))(t)), "name: cua-driver") {
			t.Error("the driver skill was not installed")
		}
	}

	refused := func(files tree, skills, reason string) {
		t.Helper()
		destination := t.TempDir()
		node(t, "install-cua-skills.mjs", files.put(t), skills, destination).Refused(t, reason)
		if entries := must(os.ReadDir(destination))(t); len(entries) != 0 {
			t.Errorf("an install refused with %q wrote %v", reason, entries)
		}
	}
	other := `{"version": "0.0.1"}`
	for _, changes := range []tree{
		{"node_modules/" + native + "/package.json": other}, {"node_modules/@trycua/cua-driver/package.json": other},
		{"dist/extensions/cua-computer/package.json": `{"dependencies": {"@trycua/cua-driver": "0.0.1"}}`},
	} {
		refused(npm.with(changes), source, "CUA skills target driver "+version)
	}
	const provenance, skill = "/provenance.json", "/cua-driver/SKILL.md"
	for _, tc := range []struct{ file, from, to, reason string }{
		{"/cua-driver/EXTRA.md", "", "extra", "but provenance lists"},
		{"/unlisted/SKILL.md", "", "extra", "do not match provenance"},
		{provenance, `"driverSourceCommit": "8`, `"driverSourceCommit": "9`, "must pin the official driver release source"},
		{provenance, `"commit": "94e97055daca90bfe4248f7a419648ed71f97c49"`, `"commit": "main"`, "cua-omarchy is not pinned to an exact commit"},
		{skill, "---\n", "", "has no frontmatter"},
		{skill, "name: cua-driver\n", "name: other\n", "SKILL.md is named other"},
		{skill, "version: " + version, "version: 0.0.1", "version 0.0.1 does not match driver"},
	} {
		copied := t.TempDir()
		if err := os.CopyFS(copied, os.DirFS(source)); err != nil {
			t.Fatal(err)
		}
		content, _ := os.ReadFile(copied + tc.file)
		changed := strings.Replace(string(content), tc.from, tc.to, 1)
		if changed == string(content) {
			t.Fatalf("%s lacks %q", tc.file, tc.from)
		}
		if err := os.MkdirAll(filepath.Dir(copied+tc.file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copied+tc.file, []byte(changed), 0o600); err != nil {
			t.Fatal(err)
		}
		refused(npm, copied, tc.reason)
	}
}

func must[T any](value T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func TestShippedConfigurationsAreValidatedByOpenClaw(t *testing.T) {
	t.Parallel()
	check := func(cli string) scripttest.Result {
		root := tree{"extensions/": "", "npm/": "", "openclaw": "#!/usr/bin/env node\n" + cli}.put(t)
		return scripttest.Script{
			Path: "gateway/verify-config-templates.mjs", Args: []string{scripttest.Path("gateway"), root + "/extensions", root + "/npm", root + "/openclaw"},
			Env: map[string]string{"OPENCLAW_AGENT_STORE_DSN": "postgresql://127.0.0.1:5432/tenant", "OPENCLAW_STATE_DIR": root, "ROOT": root},
		}.Run(t)
	}
	const valid = `const fs = require("node:fs"), env = process.env;
const config = fs.readFileSync(env.OPENCLAW_CONFIG_PATH, "utf8");
const template = env.GATEWAY_CLASS === "shared" ? "openclaw.template.json" : "openclaw.isolated.template.json";
const shipped = fs.readFileSync(env.SHIPPED + "/" + template, "utf8");
const offline = env.OPENCLAW_OFFLINE === "1" && process.argv.slice(2).join(" ") === "config validate --json";
const buildOnly = env.OPENCLAW_AGENT_STORE_DSN === "postgresql://config-validation@127.0.0.1:5432/config_validation";
const plugins = ["extensions", "npm"].every(name => fs.realpathSync(env.OPENCLAW_STATE_DIR + "/" + name) === fs.realpathSync(env.ROOT + "/" + name));
const temporary = env.OPENCLAW_STATE_DIR !== env.ROOT;
console.log(JSON.stringify({ valid: offline && buildOnly && plugins && temporary && config === shipped }));`
	result := check(strings.Replace(valid, "env.SHIPPED", encode(t, scripttest.Path("gateway")), 1)).Succeeded(t)
	for _, name := range []string{"openclaw.template.json", "openclaw.isolated.template.json"} {
		if !strings.Contains(result.Stdout, "PASS "+name) {
			t.Errorf("%s was not checked: %s", name, result.Stdout)
		}
	}
	for cli, reason := range map[string]string{
		`console.log('{"valid": false}')`: "Native rejected the shipped config",
		`console.log("{}")`:               "Native rejected the shipped config",
		`console.log("ok")`:               "returned invalid JSON",
		`process.exit(3)`:                 "Native config validation failed (3)",
		`console.log('{"valid": true, "warnings": [{"message": "skill-workshop plugin policy ignored"}]}')`: "ignores the shipped Workshop policy",
		`if (process.env.GATEWAY_CLASS === "isolated") process.exit(4); console.log('{"valid": true}')`:     "openclaw.isolated.template.json: Native config validation failed (4)",
	} {
		check(cli).Refused(t, reason)
	}
}

func TestBuilderBaseInputsKeepOnlyWhatTheBaseImageInstalls(t *testing.T) {
	t.Parallel()
	run := func(manifest string) scripttest.Result {
		return scripttest.Script{Path: "gateway/isolated-toolchain/base-inputs.mjs", Stdin: manifest}.Run(t)
	}
	shipped := string(must(os.ReadFile(scripttest.Path("gateway/isolated-toolchain/groups.json")))(t))
	groups := decode[object](t, shipped)
	base := decode[object](t, run(shipped).Succeeded(t).Stdout)
	wants(t, base, map[string]string{"pythonPackages": encode(t, groups["pythonPackages"]), "standaloneTools": encode(t, groups["standaloneTools"])})

	change := func(edit func(object)) string {
		copied := decode[object](t, shipped)
		edit(copied)
		return encode(t, copied)
	}
	npm := change(func(m object) {
		for _, group := range m["groups"].([]any) {
			if group.(object)["delivery"] == "npm" {
				group.(object)["npmPackages"] = object{"left-pad": "1.0.0"}
			}
		}
	})
	if run(npm).Succeeded(t).Stdout != run(change(func(object) {})).Stdout {
		t.Error("an npm package change rebuilds the base image")
	}
	for reason, edit := range map[string]func(object){
		"unsupported isolated tool groups schema":   func(m object) { m["schemaVersion"] = 2 },
		"groups must be an array":                   func(m object) { m["groups"] = object{} },
		"enabled must be boolean":                   func(m object) { m["groups"].([]any)[0].(object)["enabled"] = "yes" },
		"unsupported isolated tool group delivery":  func(m object) { m["groups"].([]any)[0].(object)["delivery"] = "curl" },
		"invalid isolated tool group":               func(m object) { m["groups"].([]any)[0].(object)["baseImagePackages"] = "curl" },
		"Python packages must be a nonempty string": func(m object) { m["pythonPackages"] = []any{} },
		"standalone helm version":                   func(m object) { m["standaloneTools"].(object)["helm"] = object{"version": "latest"} },
		"gcloud checksum":                           func(m object) { delete(m["standaloneTools"].(object)["gcloud"].(object), "sha256") },
	} {
		run(change(edit)).Refused(t, reason)
	}
}

func TestEntrypointShims(t *testing.T) {
	t.Parallel()
	const echo = "#!/bin/sh\necho \"$@\" opts=$NODE_OPTIONS threads=$UV_THREADPOOL_SIZE procs=$GOMAXPROCS\n"
	const supervisor = "#!/bin/sh\nif [ \"$1\" = --supports ]; then [ \"$2\" = known ]; exit; fi\necho supervisor \"$@\" opts=$NODE_OPTIONS threads=$UV_THREADPOOL_SIZE procs=$GOMAXPROCS\n"
	root := tree{
		"supervisor": supervisor, "tool": echo, "bin/node": "#!/bin/sh\necho node \"$@\" opts=$NODE_OPTIONS\n",
		"scripts/entrypoints/known.ts": "#!/bin/sh\necho script\n", "scripts/entrypoints/old.ts": "#!/bin/sh\necho script\n", "scripts/entrypoints/plain.ts": "#!/bin/sh\necho script \"$@\"\n",
		"scripts/bundled-entrypoints/known.mjs": "", "scripts/bundled-entrypoints/old.mjs": "", "scripts/shared-runners/small.mjs": "",
	}.put(t)
	run := func(script string, args ...string) scripttest.Result {
		return scripttest.Script{Path: "gateway/" + script, Args: args, Env: map[string]string{
			"OCTOGEE_SUPERVISOR_BIN": root + "/supervisor", "PATH": root + "/bin:" + os.Getenv("PATH"),
		}}.Run(t)
	}
	entrypoint := func(name string) string { return root + "/scripts/entrypoints/" + name + ".ts" }
	for _, tc := range []struct {
		script string
		args   []string
		want   string
	}{
		{"bundled-entrypoint-runner.sh", []string{entrypoint("known"), "a", "b c"}, "supervisor known a b c "},
		{"bundled-entrypoint-runner.sh", []string{entrypoint("old"), "a"}, "node " + root + "/scripts/bundled-entrypoints/old.mjs a "},
		{"bundled-entrypoint-runner.sh", []string{entrypoint("small"), "a"}, "node " + root + "/scripts/shared-runners/small.mjs a "},
		{"bundled-entrypoint-runner.sh", []string{entrypoint("plain"), "a"}, "script a"},
		{"bundled-entrypoint-runner.sh", []string{root + "/tool", "a"}, "a opts="},
		{"shared-auxiliary-runner.sh", []string{"/octogee/scripts/entrypoints/known.ts", "a"}, "supervisor known a opts=--v8-pool-size=1 threads=1 procs=1"},
		{"shared-auxiliary-runner.sh", []string{"/octogee/scripts/entrypoints/other.ts", "a"}, "node /octogee/scripts/shared-runners/other.mjs a opts=--v8-pool-size=1"},
		{"retired-tsx-shim.sh", []string{"--no-warnings", "--tsconfig", "x.json", "--import=y", "--", root + "/tool", "-e", "a"}, "-e a "},
		{"retired-tsx-shim.sh", []string{root + "/tool", "a"}, "a "},
	} {
		if result := run(tc.script, tc.args...).Succeeded(t); !strings.HasPrefix(result.Stdout, tc.want) {
			t.Errorf("%s %v printed %q, want %q", tc.script, tc.args, result.Stdout, tc.want)
		}
	}
	run("shared-auxiliary-runner.sh", "/tmp/entrypoints/known.ts").Refused(t, "Expected a Shared runner entrypoint")
	run("retired-tsx-shim.sh", "-e", "code").Refused(t, "unsupported flag -e")
	run("retired-tsx-shim.sh", "--no-warnings").Refused(t, "target script required")
}

func TestCompiledRuntimeEmbedsCodex(t *testing.T) {
	t.Parallel()
	const manifest = `{"mode": "aot", "plugins": {"contract": {
		"plugins": {"codex": {"runtime": [{"source": "dist/extensions/codex/index.js", "entry": "/$bunfs/root/runtime/dist/extensions/codex/index.js"}]}},
		"sdk": {"openclaw/plugin-sdk/native-hook-relay-runtime": {"source": "dist/plugin-sdk/native-hook-relay-runtime.js", "entry": "/$bunfs/root/runtime/dist/plugin-sdk/native-hook-relay-runtime.js"}}}}}`
	const report = `{"inspectionScope": "cli", "plugin": {"id": "codex", "origin": "bundled", "status": "loaded", "imported": true}}`
	check := func(manifest, report string) scripttest.Result {
		return scripttest.Script{Path: "gateway/openclaw-tarball/qualify/verify-codex-aot.mjs", Args: []string{tree{"manifest.json": manifest}.put(t) + "/manifest.json"}, Stdin: report}.Run(t)
	}
	check(manifest, report).Succeeded(t)
	for _, tc := range []struct{ from, to, reason string }{
		{`"aot"`, `"jit"`, "Missing embedded Codex runtime"},
		{`runtime/dist/extensions/codex`, `other/dist/extensions/codex`, "Missing embedded Codex runtime"},
		{`openclaw/plugin-sdk/native-hook-relay-runtime`, `openclaw/plugin-sdk/other`, "Missing embedded native-hook relay"},
	} {
		check(strings.Replace(manifest, tc.from, tc.to, 1), report).Refused(t, tc.reason)
	}
	for from, to := range map[string]string{`"cli"`: `"gateway"`, `"bundled"`: `"global"`, `"loaded"`: `"error"`, `true`: `false`} {
		check(manifest, strings.Replace(report, from, to, 1)).Refused(t, "Expected loaded bundled Codex")
	}
}

package openclaw

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	voiceContract = "gateway/verify-voice-plugin-contract.mjs"
	otherContract = "gateway/verify-other-plugin-contract.mjs"
	brokerRuntime = "gateway/verify-broker-plugin-runtime.mjs"

	// OpenClaw prepares its checkout for packing and puts it back afterwards.
	prepack = `import fs from "node:fs";
export async function preparePrepackArtifacts() {
  if (process.env.REJECT === "prepare") throw new Error("not ready to pack");
  const files = ["package.json", "CHANGELOG.md"];
  fs.writeFileSync("backup.json", JSON.stringify(Object.fromEntries(files.map(file => [file, fs.readFileSync(file, "utf8")]))));
  const { devDependencies, ...published } = JSON.parse(fs.readFileSync("package.json", "utf8"));
  fs.writeFileSync("package.json", JSON.stringify(published));
  fs.writeFileSync("prepared.json", JSON.stringify(published));
  fs.writeFileSync("CHANGELOG.md", "prepared");
  fs.writeFileSync("dist/inventory.json", "[]");
}`
	postpack = `import fs from "node:fs";
console.error("putting the checkout back");
if (process.env.REJECT === "restore") throw new Error("cannot put it back");
const backup = JSON.parse(fs.readFileSync("backup.json", "utf8"));
if (![backup["package.json"], fs.readFileSync("prepared.json", "utf8")].includes(fs.readFileSync("package.json", "utf8"))) throw new Error("the manifest changed");
for (const [file, content] of Object.entries(backup)) fs.writeFileSync(file, content);
for (const file of ["backup.json", "prepared.json", "dist/inventory.json"]) fs.unlinkSync(file);`
	companion = `set -eu
[ "${REJECT:-}" != companion ] || { echo "no companion" >&2; exit 43; }
mkdir "$OPENCLAW_PLUGIN_NPM_PACK_OUTPUT_DIR/package"
cp "$2"/* "$OPENCLAW_PLUGIN_NPM_PACK_OUTPUT_DIR/package/"
tar -czf "$OPENCLAW_PLUGIN_NPM_PACK_OUTPUT_DIR/companion.tgz" -C "$OPENCLAW_PLUGIN_NPM_PACK_OUTPUT_DIR" package`
	compiler = `if (process.env.REJECT === "types") { console.error("the SDK changed"); process.exit(2); }`
	contract = `console.error("checked", process.argv[1].split("/").pop(), process.argv[3]);
if (process.env.REJECT === "runtime" && process.argv[1].includes("runtime")) throw new Error("the broker does not load");`
	npmPatch = `--- a/node_modules/undici/index.js
+++ b/node_modules/undici/index.js
@@ -1 +1 @@
-module.exports = "registry";
+module.exports = "patched";
`
)

type packing struct {
	platform, fork, out, commit string
	files                       map[string]string
}

func packable(t *testing.T, change func(*packing)) packing {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := packing{platform: filepath.Join(root, "platform"), fork: filepath.Join(root, "fork"), out: filepath.Join(root, "out")}
	copyTree(t, p.platform, tooling+"/pack-fork-tarball.sh", voiceContract)
	for file, content := range map[string]string{
		otherContract: contract, brokerRuntime: contract, tooling + "/npm-1.0.0.patch": npmPatch,
		tooling + "/emit-plugin-types.mjs": `import fs from "node:fs"; fs.mkdirSync(process.argv[3]); fs.writeFileSync(process.argv[3] + "/source", process.argv[2]);`,
	} {
		nodetest.Write(t, filepath.Join(p.platform, file), content, 0o600)
	}
	cli := "#!/usr/bin/env node\nconsole.log(require('undici'));\n"
	p.files = map[string]string{
		".gitignore": "node_modules/\n", "CHANGELOG.md": "source\n", "tsconfig.json": `{"compilerOptions":{"paths":{}}}`,
		"dist/index.js": "", "dist/install.js": `require("node:fs").writeFileSync(__dirname + "/installed", "");`,
		"package.json": nodetest.JSON(t, object{
			"name": "openclaw", "version": version, "files": []string{"dist/", "CHANGELOG.md"}, "scripts": object{"install": "node dist/install.js"},
			"exports": object{"./plugin-sdk/realtime-voice": "./dist/index.js"}, "bundleDependencies": []string{"devtools"},
			"dependencies":    object{"@openclaw/ai": "workspace:*", "devtools": "1.0.0", "npm": "1.0.0"},
			"devDependencies": object{"@openclaw/internal": "workspace:*"},
		}),
		"packages/ai/package.json": `{"name":"@openclaw/ai","version":"1.0.0"}`, "packages/ai/index.js": `module.exports = "workspace";`,
		"scripts/tsx.mjs": "", "scripts/openclaw-prepack.ts": prepack, "scripts/openclaw-postpack.mjs": postpack, "scripts/plugin-npm-publish.sh": companion,
		"scripts/lib/package-bundle-dependencies.mts":       "export const listBundleDependencies = manifest => manifest.bundleDependencies;",
		"scripts/lib/packed-openclaw-tarballs.mts":          "export const DEFAULT_PACKAGE_PACK_TIMEOUT_MS = 1000;",
		"scripts/lib/package-bundled-links.mts":             "export async function materializeMissingBundledDependencies() {}",
		"node_modules/typescript/lib/tsc.js":                compiler,
		"node_modules/devtools/package.json":                `{"name":"devtools","version":"1.0.0"}`,
		"node_modules/devtools/index.js":                    `module.exports = "patched upstream";`,
		"node_modules/npm/package.json":                     `{"name":"npm","version":"1.0.0","bin":{"npm":"npm.js","npx":"npx.js"},"dependencies":{"undici":"1.0.0"},"bundleDependencies":["undici"]}`,
		"node_modules/npm/npm.js":                           cli,
		"node_modules/npm/npx.js":                           cli,
		"node_modules/npm/node_modules/undici/index.js":     "module.exports = \"registry\";\n",
		"node_modules/npm/node_modules/undici/package.json": `{"name":"undici","version":"1.0.0"}`,
	}
	for directory, name := range map[string]string{"codex": "@openclaw/codex", "parallel": "@openclaw/parallel-plugin", "openshell": "@openclaw/openshell-sandbox"} {
		p.files["extensions/"+directory+"/package.json"] = nodetest.JSON(t, object{"name": name, "version": version})
		p.files["extensions/"+directory+"/index.js"] = "// from this checkout"
	}
	change(&p)
	for file, content := range p.files {
		nodetest.Write(t, filepath.Join(p.fork, file), content, 0o700)
	}
	if err := os.Mkdir(filepath.Join(p.fork, "node_modules/@openclaw"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../packages/ai", filepath.Join(p.fork, "node_modules/@openclaw/ai")); err != nil {
		t.Fatal(err)
	}
	nodetest.Git(t, p.fork, "init", "-q")
	nodetest.Git(t, p.fork, "add", "-A")
	nodetest.Git(t, p.fork, "commit", "-qm", "source")
	p.commit = nodetest.Git(t, p.fork, "rev-parse", "HEAD")
	return p
}

func npm(call scripttest.Call) scripttest.Reply {
	path, err := exec.LookPath("npm")
	if err != nil {
		return scripttest.Fail(err.Error())
	}
	command := exec.Command(path, call.Args...)
	command.Dir, command.Env = call.Dir, append(call.Env, "npm_config_offline=true")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return scripttest.Fail(err.Error())
	}
	return scripttest.Reply{Stdout: stdout.String(), Stderr: stderr.String(), Exit: command.ProcessState.ExitCode()}
}

func (p packing) pack(t *testing.T, reject string, tools map[string]func(scripttest.Call) scripttest.Reply) scripttest.Result {
	t.Helper()
	if tools == nil {
		tools = map[string]func(scripttest.Call) scripttest.Reply{}
	}
	if tools["npm"] == nil {
		tools["npm"] = npm
	}
	return scripttest.Script{
		Path: filepath.Join(p.platform, tooling, "pack-fork-tarball.sh"), Args: []string{p.fork, p.out},
		Env: map[string]string{"OPENCLAW_SKIP_BUILD": "1", "REJECT": reject}, Tools: tools,
	}.Run(t)
}

func TestPacksAnOpenClawThatInstallsWithoutARegistry(t *testing.T) {
	t.Parallel()
	p := packable(t, func(*packing) {})
	nodetest.Write(t, filepath.Join(p.out, "openclaw-2025.1.1.tgz"), "an earlier build", 0o600)
	result := p.pack(t, "", nil).Succeeded(t)
	tarball := strings.TrimSpace(result.Stdout)
	if tarball != filepath.Join(p.out, "openclaw-"+version+".tgz") || exists(filepath.Join(p.out, "openclaw-2025.1.1.tgz")) {
		t.Errorf("packed %q", tarball)
	}
	for _, line := range []string{"[voice-sdk] native source contract passed: " + p.commit, "checked verify-other-plugin-contract.mjs " + p.commit, "checked verify-broker-plugin-runtime.mjs " + p.commit} {
		if !strings.Contains(result.Stderr, line) {
			t.Errorf("no %q in:\n%s", line, result.Stderr)
		}
	}
	if got := nodetest.Read(t, filepath.Join(p.out, "openclaw-plugin-types/source")); got != p.fork {
		t.Errorf("the plugin types describe %s", got)
	}
	if left := nodetest.Git(t, p.fork, "status", "--porcelain"); left != "" {
		t.Errorf("the checkout is left with:\n%s", left)
	}

	prefix := t.TempDir()
	if err := os.Mkdir(filepath.Join(prefix, "lib"), 0o700); err != nil {
		t.Fatal(err)
	}
	installed := npm(scripttest.Call{Args: []string{"install", "--global", "--prefix", prefix, "--strict-allow-scripts", "--allow-scripts=file:" + tarball, "--no-audit", "--no-fund", tarball}, Dir: prefix, Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + prefix}})
	if installed.Exit != 0 {
		t.Fatalf("install: %s", installed.Stderr)
	}
	installation := filepath.Join(prefix, "lib/node_modules/openclaw")
	load := `const { createRequire } = require("node:module"); const load = createRequire(process.argv[1] + "/dist/index.js");
console.log(JSON.stringify([load("@openclaw/ai"), load("devtools"), createRequire(load.resolve("npm/package.json"))("undici")]));`
	loaded, err := exec.Command(nodetest.Binary(t), "-e", load, installation).CombinedOutput()
	if err != nil || strings.TrimSpace(string(loaded)) != `["workspace","patched upstream","patched"]` {
		t.Errorf("the installed packages are %s (%v)", loaded, err)
	}
	for _, file := range []string{"dist/installed", "dist/inventory.json"} {
		if !exists(filepath.Join(installation, file)) {
			t.Errorf("the installation has no %s", file)
		}
	}
	for _, name := range []string{"openclaw-codex", "openclaw-parallel-plugin", "openclaw-openshell-sandbox"} {
		runtime, err := exec.Command("tar", "-xzOf", filepath.Join(installation, "vendor", name+".tgz"), "package/index.js").Output()
		if err != nil || string(runtime) != "// from this checkout" {
			t.Errorf("%s holds %q (%v)", name, runtime, err)
		}
	}
	if manifest := nodetest.Read(t, filepath.Join(installation, "package.json")); strings.Contains(manifest, "workspace:") {
		t.Errorf("the package still names workspace dependencies:\n%s", manifest)
	}
}

func TestPacksNothingItCannotTrustAndLeavesTheCheckoutAsItWas(t *testing.T) {
	t.Parallel()
	failing := func(tool string, when func(scripttest.Call) bool) map[string]func(scripttest.Call) scripttest.Reply {
		return map[string]func(scripttest.Call) scripttest.Reply{tool: func(call scripttest.Call) scripttest.Reply {
			if when(call) {
				return scripttest.Fail(tool + " refused")
			}
			return npm(call)
		}}
	}
	always := func(scripttest.Call) bool { return true }
	inside := func(directory string) func(scripttest.Call) bool {
		return func(call scripttest.Call) bool { return filepath.Base(call.Dir) == directory }
	}
	inventory := func(path string) map[string]func(scripttest.Call) scripttest.Reply {
		return map[string]func(scripttest.Call) scripttest.Reply{"npm": func(call scripttest.Call) scripttest.Reply {
			if call.Has("--dry-run") {
				return scripttest.Out(`[{"files":[{"path":"` + path + `","mode":420}]}]`)
			}
			return npm(call)
		}}
	}
	for name, test := range map[string]struct {
		change func(*packing)
		reject string
		tools  map[string]func(scripttest.Call) scripttest.Reply
		reason string
	}{
		"changed plugin SDK":      {reject: "types", reason: "Native voice SDK contract failed"},
		"broker that cannot load": {reject: "runtime", reason: "the broker does not load"},
		"preparation fails":       {reject: "prepare", reason: "not ready to pack"},
		"companion fails":         {reject: "companion", reason: "no companion"},
		"no room for a backup":    {tools: failing("mktemp", always), reason: "mktemp refused"},
		"backup fails":            {tools: failing("cp", always), reason: "cp refused"},
		"workspace package fails": {tools: failing("npm", inside("ai")), reason: "npm refused"},
		"final pack fails":        {tools: failing("npm", inside("fork")), reason: "npm refused"},
		"path above the package":  {tools: inventory("../outside"), reason: "path escapes the stage: ../outside"},
		"absolute path":           {tools: inventory("/outside"), reason: "path escapes the stage: /outside"},
		"other npm version":       {change: func(p *packing) { p.files["node_modules/npm/package.json"] = `{"name":"npm","version":"1.0.1"}` }, reason: "installed npm does not match the source dependency"},
		"other npm contents":      {change: func(p *packing) { p.files["node_modules/npm/node_modules/undici/index.js"] = "changed\n" }, reason: "patch does not apply"},
		"nested workspace package": {change: func(p *packing) {
			p.files["packages/ai/package.json"] = `{"name":"@openclaw/ai","version":"1.0.0","dependencies":{"@openclaw/b":"workspace:*"}}`
		}, reason: "carries nested runtime workspace:* specs (@openclaw/b)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if test.change == nil {
				test.change = func(*packing) {}
			}
			p := packable(t, test.change)
			result := p.pack(t, test.reject, test.tools).Refused(t, test.reason)
			if left := nodetest.Git(t, p.fork, "status", "--porcelain"); left != "" {
				t.Errorf("the checkout is left with:\n%s", left)
			}
			if packed, _ := filepath.Glob(filepath.Join(p.out, "openclaw-*.tgz")); len(packed) > 0 || result.Stdout != "" {
				t.Errorf("packed %v and printed %q", packed, result.Stdout)
			}
			if restored := strings.Contains(result.Stderr, "putting the checkout back"); restored != (test.reject != "types" && test.reject != "runtime" && test.reject != "prepare") {
				t.Errorf("OpenClaw restored its own files: %t", restored)
			}
		})
	}
}

func TestPacksOnlyACleanCheckout(t *testing.T) {
	t.Parallel()
	for file, reason := range map[string]string{"CHANGELOG.md": "OpenClaw source must be clean", "vendor/kept": "pre-existing ignored vendor path"} {
		p := packable(t, func(*packing) {})
		nodetest.Write(t, filepath.Join(p.fork, file), "work in progress", 0o600)
		p.pack(t, "", nil).Refused(t, reason).Never(t, "npm")
		if nodetest.Read(t, filepath.Join(p.fork, file)) != "work in progress" {
			t.Errorf("%s was changed", file)
		}
	}
	p := packable(t, func(*packing) {})
	nodetest.Tool(t, voiceContract, scripttest.Script{Args: []string{p.fork, strings.Repeat("0", 40)}}).Refused(t, "does not match the requested commit")
}

func TestReportsACheckoutItCouldNotPutBack(t *testing.T) {
	t.Parallel()
	p := packable(t, func(*packing) {})
	if result := p.pack(t, "restore", nil).Refused(t, "cannot put it back"); result.Stdout != "" {
		t.Errorf("reported %q as packed", result.Stdout)
	}
	if !exists(filepath.Join(p.fork, "backup.json")) {
		t.Error("OpenClaw's backup is gone")
	}
}

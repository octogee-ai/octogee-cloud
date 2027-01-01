package openclaw

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	types   = "gateway/openclaw-plugin-types"
	esbuild = "scripts/node_modules/.bin/esbuild"
)

func extensions(t *testing.T) []string {
	t.Helper()
	var directories []string
	for _, root := range []string{"gateway/extensions/platform", "gateway/bundled-extensions"} {
		manifests, err := filepath.Glob(scripttest.Path(root, "*/openclaw.plugin.json"))
		if err != nil || len(manifests) == 0 {
			t.Fatalf("no extensions in %s: %v", root, err)
		}
		for _, manifest := range manifests {
			directories = append(directories, filepath.Join(root, filepath.Base(filepath.Dir(manifest))))
		}
	}
	return directories
}

func sources(t *testing.T, extension string) map[string]string {
	t.Helper()
	root := t.TempDir()
	copyTree(t, root, extension)
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, ".ts") {
			files[strings.TrimPrefix(path, root+"/")] = nodetest.Read(t, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestThePluginTypesDescribeThePinnedOpenClaw(t *testing.T) {
	t.Parallel()
	provenance := nodetest.Decode[struct {
		OpenclawVersion, SourceSha string
		Subpaths                   []string
		Files                      map[string]string
	}](t, nodetest.Read(t, scripttest.Path(types, "provenance.json")))
	pin := nodetest.Decode[struct{ SourceSha string }](t, nodetest.Read(t, scripttest.Path(pinFile)))
	if provenance.SourceSha != pin.SourceSha {
		t.Errorf("the types were emitted from %s, but the pin is %s", provenance.SourceSha, pin.SourceSha)
	}
	emit := func(without string) (scripttest.Result, string) {
		checkout, exports := t.TempDir(), object{}
		for _, subpath := range provenance.Subpaths {
			if subpath != without {
				exports["./plugin-sdk/"+subpath] = object{"default": "./dist/" + subpath + ".js"}
			}
			nodetest.Write(t, filepath.Join(checkout, "src/plugin-sdk", subpath+".ts"), "export {};", 0o600)
		}
		nodetest.Write(t, filepath.Join(checkout, "package.json"), nodetest.JSON(t, object{"name": "openclaw", "version": provenance.OpenclawVersion, "exports": exports}), 0o600)
		out := filepath.Join(t.TempDir(), "types")
		return nodetest.Tool(t, tooling+"/emit-plugin-types.mjs", scripttest.Script{Args: []string{checkout, out, "--source-sha=" + pin.SourceSha, "--skip-verify"}}), out
	}
	result, out := emit("")
	result.Succeeded(t)
	for _, file := range append([]string{"provenance.json"}, keys(provenance.Files)...) {
		committed := nodetest.Read(t, scripttest.Path(types, file))
		if committed != nodetest.Read(t, filepath.Join(out, file)) {
			t.Errorf("%s differs from what the emitter writes", file)
		}
		if want, listed := provenance.Files[file]; listed && hash(committed) != want {
			t.Errorf("the provenance records another %s", file)
		}
	}
	refused, out := emit("plugin-entry")
	if refused.Refused(t, "missing required exports: ./plugin-sdk/plugin-entry"); exists(out) {
		t.Error("types were written for an incomplete OpenClaw")
	}
}

func keys(entries map[string]string) []string {
	var names []string
	for name := range entries {
		names = append(names, name)
	}
	return names
}

func TestEveryExtensionPassesTheStrictTypeCheck(t *testing.T) {
	t.Parallel()
	directive := regexp.MustCompile(`@ts-(?:expect-error|ignore|nocheck)\b`)
	for _, extension := range extensions(t) {
		t.Run(filepath.Base(extension), func(t *testing.T) {
			t.Parallel()
			for file, source := range sources(t, extension) {
				if directive.MatchString(source) {
					t.Errorf("%s silences the type checker", file)
				}
			}
			project := scripttest.Path("gateway/extension-sdk-types/tsconfigs", filepath.Base(extension)+".json")
			command := exec.Command(scripttest.Path("scripts/node_modules/.bin/tsc"), "--noEmit", "--pretty", "false", "-p", project)
			if out, err := command.CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}

func TestEveryExtensionShipsAsOneBundleOpenClawCanLoad(t *testing.T) {
	t.Parallel()
	staged, installed := t.TempDir(), []string(nil)
	for _, extension := range extensions(t) {
		root := t.TempDir()
		copyTree(t, root, extension)
		if err := os.Rename(filepath.Join(root, extension), filepath.Join(staged, filepath.Base(extension))); err != nil {
			t.Fatal(err)
		}
		installed = append(installed, scripttest.Path(extension, "node_modules"))
	}
	environment := map[string]string{"OCTOGEE_EXTENSION_NODE_PATH": strings.Join(installed, ":")}
	built := nodetest.Tool(t, "gateway/build-extensions.mjs", scripttest.Script{Args: []string{staged, scripttest.Path(esbuild)}, Env: environment}).Succeeded(t)
	if strings.Contains(built.Output(), "Cannot find base config file") {
		t.Errorf("an extension depends on a tsconfig the image does not have:\n%s", built.Output())
	}
	verify := func(args ...string) scripttest.Result {
		return nodetest.Tool(t, "gateway/verify-extension-bundles.mjs", scripttest.Script{Args: append([]string{staged}, args...)})
	}
	verified := verify().Succeeded(t)
	for _, extension := range extensions(t) {
		if !strings.Contains(verified.Stderr, "ok: "+filepath.Base(extension)) {
			t.Errorf("%s was not verified", extension)
		}
		if exists(filepath.Join(staged, filepath.Base(extension), "index.ts")) {
			t.Errorf("%s ships its source", extension)
		}
	}
	native := filepath.Join(t.TempDir(), "runtime")
	nodetest.Write(t, filepath.Join(native, "openclaw-install-owner.json"), "{}", 0o600)
	exporting := func(exports object) {
		nodetest.Write(t, filepath.Join(native, "package.json"), nodetest.JSON(t, object{"name": "openclaw", "exports": exports}), 0o600)
	}
	exporting(object{"./plugin-sdk/*": "./dist/plugin-sdk/*.js"})
	verify(native).Succeeded(t)
	exporting(object{})
	verify(native).Refused(t, "does not export openclaw/plugin-sdk/")
	nodetest.Write(t, filepath.Join(staged, filepath.Base(extensions(t)[0]), "index.js"), `import "left-pad"; export default {};`, 0o600)
	verify().Refused(t, "imports outside the bundle: left-pad")
}

func TestBundlesADependencyWithoutRunningItsInstallScript(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker, plugin := filepath.Join(root, "ran"), filepath.Join(root, "extensions/octogee-probe-tools")
	nodetest.Write(t, filepath.Join(root, "dependency/package.json"), nodetest.JSON(t, object{"name": "probe", "version": "1.0.0", "main": "index.js", "scripts": object{"install": "touch " + marker}}), 0o600)
	nodetest.Write(t, filepath.Join(root, "dependency/index.js"), "module.exports = { answer: 4242 };", 0o600)
	nodetest.Write(t, filepath.Join(plugin, "package.json"), nodetest.JSON(t, object{"name": "octogee-probe-tools", "version": "0.0.0", "type": "module", "dependencies": object{"probe": "file:../../dependency"}}), 0o600)
	nodetest.Write(t, filepath.Join(plugin, "openclaw.plugin.json"), `{"id":"octogee-probe-tools"}`, 0o600)
	nodetest.Write(t, filepath.Join(plugin, "index.ts"), `import probe from "probe"; export const answer = probe.answer;`, 0o600)
	lock := exec.Command("npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund")
	lock.Dir = plugin
	if out, err := lock.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	nodetest.Tool(t, "gateway/build-extensions.mjs", scripttest.Script{Args: []string{filepath.Dir(plugin), scripttest.Path(esbuild)}}).Succeeded(t)
	if !strings.Contains(nodetest.Read(t, filepath.Join(plugin, "index.js")), "4242") || exists(marker) || exists(filepath.Join(plugin, "node_modules")) {
		t.Error("the dependency was not bundled safely")
	}
}

func TestPublishesAPluginFromItsCommittedSource(t *testing.T) {
	t.Parallel()
	const plugin = "octogee-broker-tools"
	path := "gateway/extensions/platform/" + plugin
	declared := nodetest.Decode[struct{ Name, Version string }](t, nodetest.Git(t, scripttest.Path(), "show", "HEAD:"+path+"/package.json"))
	owner, _, _ := strings.Cut(strings.TrimPrefix(declared.Name, "@"), "/")
	release := func(version string, args ...string) (scripttest.Result, string) {
		tarball := filepath.Join(t.TempDir(), "release.tgz")
		return scripttest.Script{
			Path: "gateway/publish-plugin.sh", Args: append([]string{plugin}, args...),
			Env: map[string]string{"EXPECTED_VERSION": version, "GITHUB_REPOSITORY": "octogee-ai/octogee-cloud", "GITHUB_REF": "refs/tags/" + plugin + "-v" + version},
			Tools: map[string]func(scripttest.Call) scripttest.Reply{"clawhub": func(call scripttest.Call) scripttest.Reply {
				nodetest.Write(t, tarball, nodetest.Read(t, call.Args[3]), 0o600)
				return scripttest.Reply{}
			}},
		}.Run(t), tarball
	}
	for _, mode := range []string{"--dry-run", "--wait"} {
		args := []string{}
		if mode == "--dry-run" {
			args = append(args, mode)
		}
		result, tarball := release(declared.Version, args...)
		published := result.Succeeded(t).Matching("clawhub --no-input package publish", "--owner "+owner, "--source-commit "+nodetest.Git(t, scripttest.Path(), "rev-parse", "HEAD"),
			"--source-path "+path, "--source-ref refs/tags/"+plugin+"-v"+declared.Version, mode)
		if len(published) != 1 || published[0].Has("--dry-run", "--wait") {
			t.Errorf("published with %v", result.Calls)
		}
		listed, err := exec.Command("tar", "-tzf", tarball).Output()
		if err != nil {
			t.Fatal(err)
		}
		files := strings.Fields(string(listed))
		slices.Sort(files)
		if want := []string{"package/LICENSE", "package/README.md", "package/index.js", "package/openclaw.plugin.json", "package/package.json"}; !slices.Equal(files, want) {
			t.Errorf("published %q, want %q", files, want)
		}
	}
	refused, _ := release("0.0.0-not-declared")
	refused.Refused(t, "is not the release version 0.0.0-not-declared").Never(t, "clawhub")
}

func TestRefusesAnExtensionThatIsNotOneLoadableBundle(t *testing.T) {
	t.Parallel()
	const working = `import { definePluginEntry } from "openclaw/plugin-sdk/core"; export default definePluginEntry({ id: "probe" });`
	native := t.TempDir()
	nodetest.Write(t, filepath.Join(native, "package.json"), `{"name":"openclaw","type":"module","exports":{"./plugin-sdk/core":"./core.js"}}`, 0o600)
	nodetest.Write(t, filepath.Join(native, "core.js"), "export const definePluginEntry = entry => entry;", 0o600)
	verify := func(t *testing.T, files map[string]string) scripttest.Result {
		t.Helper()
		root := t.TempDir()
		for file, content := range files {
			nodetest.Write(t, filepath.Join(root, "octogee-probe-tools", file), content, 0o600)
		}
		return nodetest.Tool(t, "gateway/verify-extension-bundles.mjs", scripttest.Script{Args: []string{root, native}})
	}
	bundle := func(changes map[string]string) map[string]string {
		files := map[string]string{"openclaw.plugin.json": "{}", "package.json": `{"type":"module"}`, "index.js": working}
		maps.Copy(files, changes)
		return files
	}
	verify(t, bundle(nil)).Succeeded(t)
	for name, test := range map[string]struct {
		changes map[string]string
		reason  string
	}{
		"installed packages":      {map[string]string{"node_modules/typebox/index.js": ""}, "node_modules is still present"},
		"npm lockfile":            {map[string]string{"package-lock.json": "{}"}, "package-lock.json is still present"},
		"pnpm lockfile":           {map[string]string{"pnpm-lock.yaml": ""}, "pnpm-lock.yaml is still present"},
		"declared dependency":     {map[string]string{"package.json": `{"type":"module","dependencies":{"typebox":"^1"}}`}, "package.json still declares dependencies (typebox)"},
		"loaded package":          {map[string]string{"index.js": `const load = require("left-pad"); export default {};`}, "imports outside the bundle: left-pad"},
		"entry that throws":       {map[string]string{"index.js": `throw new Error("boom");`}, "failed to load: Error: boom"},
		"entry without a plugin":  {map[string]string{"index.js": "export const other = 1;"}, "bundle entry has no default plugin export"},
		"function OpenClaw lacks": {map[string]string{"index.js": `import { absent } from "openclaw/plugin-sdk/core"; export default { absent };`}, "absent"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			verify(t, bundle(test.changes)).Refused(t, "FAILED octogee-probe-tools: ", test.reason)
		})
	}
	withoutEntry := bundle(nil)
	delete(withoutEntry, "index.js")
	verify(t, withoutEntry).Refused(t, "index.js is missing")
}

func TestBuildsNoExtensionFromUnlockedDependencies(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for file, content := range map[string]string{
		"openclaw.plugin.json": "{}", "package.json": `{"type":"module","dependencies":{"left-pad":"^1"}}`, "index.ts": `import pad from "left-pad"; export default { pad };`,
	} {
		nodetest.Write(t, filepath.Join(root, "octogee-probe-tools", file), content, 0o600)
	}
	installs := map[string]func(scripttest.Call) scripttest.Reply{"npm": func(scripttest.Call) scripttest.Reply { return scripttest.Reply{} }}
	nodetest.Tool(t, "gateway/build-extensions.mjs", scripttest.Script{Args: []string{root, scripttest.Path(esbuild)}, Tools: installs}).
		Refused(t, "octogee-probe-tools declares dependencies (left-pad)").Never(t, "npm")
}

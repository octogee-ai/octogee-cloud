package images

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func symlink(t *testing.T, to, path string) {
	t.Helper()
	if err := os.Symlink(to, path); err != nil {
		t.Fatal(err)
	}
}

func hash(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

func TestScansEveryPublishedImageByDigest(t *testing.T) {
	t.Parallel()
	type options struct {
		commit, platform, missing, fail string
	}
	scan := func(t *testing.T, o options) (scripttest.Result, string, string) {
		t.Helper()
		images := map[string]any{}
		for _, name := range everyImage() {
			platforms := map[string]string{"linux/amd64": digest("2"), "linux/arm64": digest("1")}
			if name == builder {
				delete(platforms, "linux/arm64")
			}
			images[name] = map[string]any{"platforms": platforms}
		}
		delete(images, o.missing)
		directory := t.TempDir()
		reports, summary := filepath.Join(directory, "reports"), filepath.Join(directory, "summary")
		manifest := nodetest.File(t, "manifest.json", nodetest.JSON(t, map[string]any{"registry": registry, "sha": o.commit, "images": images}))
		result := scripttest.Script{
			Path: "scripts/ci/scan-cloud-images.sh", Args: []string{manifest, commit, o.platform, reports}, Env: map[string]string{"GITHUB_STEP_SUMMARY": summary},
			Tools: map[string]func(scripttest.Call) scripttest.Reply{"trivy": func(call scripttest.Call) scripttest.Reply {
				if o.fail != "" && strings.Contains(call.String(), o.fail) {
					return scripttest.Fail("trivy stopped")
				}
				findings := `{"Severity":"CRITICAL"},{"Severity":"LOW"}`
				if call.Has("--vex") {
					findings = `{"Severity":"LOW"}`
				}
				nodetest.Write(t, call.Flag("--output"), `{"Results":[{"Vulnerabilities":[`+findings+`]},{}]}`, 0o600)
				return scripttest.Reply{}
			}},
		}.Run(t)
		text, _ := os.ReadFile(summary)
		return result, string(text), reports
	}
	for platform, test := range map[string]struct {
		images []string
		digest string
	}{"linux/arm64": {everyArch, digest("1")}, "linux/amd64": {everyImage(), digest("2")}} {
		t.Run(platform, func(t *testing.T) {
			t.Parallel()
			result, summary, reports := scan(t, options{commit: commit, platform: platform})
			result.Succeeded(t)
			for _, name := range test.images {
				reference := registry + "/" + name + "@" + test.digest
				if len(result.Matching("image --image-src remote --platform "+platform, reference)) == 0 || !strings.Contains(summary, "`"+reference+"` | 1 | 0 | 0 | 1 | 0 |") {
					t.Errorf("%s was not reported", reference)
				}
				if len(result.Matching("convert --format cyclonedx", filepath.Join(reports, name+".trivy.json"))) != 1 {
					t.Errorf("%s has no SBOM", name)
				}
			}
			if scans := result.Matching("image --image-src remote"); len(scans) != len(test.images)+1 {
				t.Errorf("%d scans for %d images", len(scans), len(test.images))
			}
			if len(result.Matching("--vex scripts/ci/vex/gateway-debian-backports.openvex.json --show-suppressed", "/octogee-gateway@"+test.digest)) != 1 {
				t.Error("the Gateway was not scanned with its own exceptions")
			}
			if !strings.Contains(summary, "octogee-gateway@"+test.digest+"` with VEX | 0 | 0 | 0 | 1 | 0 |") {
				t.Errorf("the adjusted Gateway findings are missing:\n%s", summary)
			}
		})
	}
	for name, test := range map[string]struct {
		options options
		reason  string
	}{
		"manifest of another commit": {options{commit: strings.Repeat("b", 40), platform: "linux/arm64"}, "does not match"},
		"image without a digest":     {options{commit: commit, platform: "linux/amd64", missing: builder}, builder + " has no valid linux/amd64 digest"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result, _, _ := scan(t, test.options)
			result.Refused(t, test.reason).Never(t, "trivy")
		})
	}
	for name, test := range map[string]struct {
		fail string
		kept []string
	}{
		"one scan fails":      {"octogee-api@", []string{"octogee-gateway.cdx.json"}},
		"adjusted scan fails": {"--vex", []string{"octogee-gateway.trivy.json", "octogee-gateway.cdx.json"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			result, _, reports := scan(t, options{commit: commit, platform: "linux/arm64", fail: test.fail})
			result.Refused(t, "could not finish")
			for _, report := range test.kept {
				nodetest.Read(t, filepath.Join(reports, report))
			}
			if len(result.Matching("mattermost-callback-router@")) == 0 {
				t.Error("the remaining images were not scanned")
			}
		})
	}
}

func TestNamesTheSharedNodeBaseByItsInputs(t *testing.T) {
	t.Parallel()
	context := t.TempDir()
	dockerfile := "FROM node AS base\nCOPY --from=other /a /b\nCOPY --chown=node npm.patch package.json /app/\n"
	files := map[string]string{"docker/octogee-node-base/Dockerfile": dockerfile, ".dockerignore": "x", "npm.patch": "patch", "package.json": "{}"}
	for path, content := range files {
		nodetest.Write(t, filepath.Join(context, path), content, 0o600)
	}
	run := func(published bool) (string, []string) {
		t.Helper()
		source := fmt.Sprintf(`import { ensureNodeBase, nodeBaseTag } from %q;
const calls = [];
const built = await ensureNodeBase({ repository: "ghcr.io/example/images", context: %[2]q, tag: nodeBaseTag(%[2]q) },
  { exists: async ref => { calls.push(ref); return %[3]t; }, run: async (command, args) => { calls.push([command, ...args].join(" ")); } });
console.log(JSON.stringify({ ...built, calls }));`, scripttest.Path("scripts/distribution/images.mjs"), context, published)
		result := scripttest.Script{Path: nodetest.Binary(t), Args: []string{"--input-type=module", "-e", source}}.Run(t).Succeeded(t)
		row := nodetest.Decode[struct {
			Tag, Result string
			Calls       []string
		}](t, result.Stdout)
		return row.Tag + " " + row.Result, row.Calls
	}
	first, calls := run(false)
	tag, _, _ := strings.Cut(first, " ")
	reference := "ghcr.io/example/images/octogee-node-base:" + tag
	if !strings.HasSuffix(first, " built") || calls[0] != reference || !strings.Contains(calls[len(calls)-1], "--tag="+reference+" ") || !strings.HasSuffix(calls[len(calls)-1], "--push "+context) {
		t.Errorf("%s: %q", first, calls)
	}
	if second, calls := run(true); second != tag+" found" || len(calls) != 1 {
		t.Errorf("a published base was rebuilt: %s %q", second, calls)
	}
	for path, content := range files {
		nodetest.Write(t, filepath.Join(context, path), content+"\n", 0o600)
		if changed, _ := run(true); strings.HasPrefix(changed, tag) {
			t.Errorf("a change to %s keeps the tag", path)
		}
		nodetest.Write(t, filepath.Join(context, path), content, 0o600)
	}
	nodetest.Write(t, filepath.Join(context, "README.md"), "unrelated", 0o600)
	if same, _ := run(true); same != tag+" found" {
		t.Errorf("a file outside the recipe changed the tag to %s", same)
	}
}

func TestStagesTheNpmPackedInsideTheOpenClawArchive(t *testing.T) {
	t.Parallel()
	stage := func(member, content string) (scripttest.Result, string) {
		directory := t.TempDir()
		nodetest.Write(t, filepath.Join(directory, member), content, 0o600)
		nodetest.Write(t, filepath.Join(directory, "npm-fork.tgz"), "stale", 0o600)
		archive := filepath.Join(directory, "openclaw-fork.tgz")
		if out, err := exec.Command("tar", "-czf", archive, "-C", directory, "package").CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		return scripttest.Script{Path: "gateway/openclaw-tarball/extract-npm.sh", Args: []string{archive}}.Run(t), filepath.Join(directory, "npm-fork.tgz")
	}
	result, staged := stage("package/vendor/npm.tgz", "npm \x00 bytes")
	result.Succeeded(t)
	if nodetest.Read(t, staged) != "npm \x00 bytes" {
		t.Error("the staged npm differs from the packed one")
	}
	for member, content := range map[string]string{"package/package.json": "{}", "package/vendor/npm.tgz": ""} {
		result, staged := stage(member, content)
		result.Refused(t)
		if left, _ := filepath.Glob(staged + "*"); len(left) > 0 {
			t.Errorf("a failed extraction left %q", left)
		}
	}
}

func TestPreparesOnlyThePinnedIsolatedToolchain(t *testing.T) {
	t.Parallel()
	lock, groups := `{"lockfileVersion":3}`, `{"groups":[{"enabled":true,"delivery":"npm","commands":["codex","chromium"]},{"enabled":false,"delivery":"npm","commands":["other"]}]}`
	prepare := func(lockPin, groupsPin string) (scripttest.Result, string) {
		root := t.TempDir()
		nodetest.Write(t, filepath.Join(root, "package-lock.json"), lock, 0o600)
		nodetest.Write(t, filepath.Join(root, "groups.json"), groups, 0o600)
		nodetest.Write(t, filepath.Join(root, "node_modules/.bin/codex"), "#!/bin/sh\necho fixture codex\n", 0o700)
		return nodetest.Tool(t, "gateway/isolated-toolchain/preinstall.mjs", scripttest.Script{
			Args: []string{root}, Env: map[string]string{"BUILDER_TOOLCHAIN_LOCK_SHA256": lockPin, "BUILDER_TOOL_GROUPS_SHA256": groupsPin},
		}), root
	}
	result, root := prepare(hash(lock), hash(groups))
	result.Succeeded(t)
	if out, err := exec.Command(filepath.Join(root, "bin/codex")).Output(); err != nil || string(out) != "fixture codex\n" {
		t.Errorf("codex printed %q, %v", out, err)
	}
	if links, _ := os.ReadDir(filepath.Join(root, "bin")); len(links) != 1 {
		t.Errorf("linked %v, want codex alone", links)
	}
	recorded := nodetest.Decode[struct{ LockSha256, GroupsSha256, BundleSha256 string }](t, nodetest.Read(t, filepath.Join(root, ".toolchain-lock.json")))
	if recorded.LockSha256 != hash(lock) || recorded.GroupsSha256 != hash(groups) || recorded.BundleSha256 != hash(lock+groups) {
		t.Errorf("recorded %+v", recorded)
	}
	for _, pins := range [][2]string{{hash("other"), hash(groups)}, {hash(lock), hash("other")}, {"", ""}} {
		result, root := prepare(pins[0], pins[1])
		result.Refused(t, "differ from image pins")
		if _, err := os.Stat(filepath.Join(root, ".toolchain-lock.json")); err == nil {
			t.Error("a refused toolchain was recorded")
		}
	}
}

func TestPacksLocalModulesOverTheirInstalledDependencies(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	source, installed := filepath.Join(root, "core"), filepath.Join(root, "installed/@octogee/core")
	nodetest.Write(t, filepath.Join(source, "package.json"), `{"name":"@octogee/core","version":"1.0.0","files":["dist"],"main":"dist/index.js"}`, 0o600)
	nodetest.Write(t, filepath.Join(source, "source-only.js"), "", 0o600)
	nodetest.Write(t, filepath.Join(installed, "node_modules/sibling/index.js"), "module.exports = 'dependency';", 0o600)
	for _, version := range []string{"first", "second"} {
		nodetest.Write(t, filepath.Join(source, "dist/index.js"), "module.exports = '"+version+" ' + require('sibling');", 0o600)
		scripttest.Script{Path: "gateway/pack-local-deps.sh", Args: []string{source, installed}}.Run(t).Succeeded(t)
		out, err := exec.Command(nodetest.Binary(t), "-p", "require(process.argv[1])", installed).Output()
		if err != nil || string(out) != version+" dependency\n" {
			t.Errorf("the installed module printed %q, %v", out, err)
		}
	}
	if _, err := os.Stat(filepath.Join(installed, "source-only.js")); err == nil {
		t.Error("an unpublished source file was installed")
	}
}

func TestIdentifiesAGatewayAndItsEdgeAsOneRelease(t *testing.T) {
	t.Parallel()
	identify := func(gateway, edge string) scripttest.Result {
		return scripttest.Script{Path: "scripts/lib/gateway-image-bundle.sh", Args: []string{gateway, edge}}.Run(t)
	}
	gateway, edge := "repo/octogee-gateway:be348ca-oc2026.7.26@"+digest("a"), "repo/gateway-edge:be348ca-oc2026.7.26@"+digest("b")
	if out := identify(gateway, edge).Succeeded(t).Stdout; out != "be348ca-oc2026.7.26\n" {
		t.Errorf("identified as %q", out)
	}
	identify(gateway, strings.Replace(edge, "be348ca", "deadbee", 1)).Refused(t, "bundle identity mismatch")
	unpinned, _, _ := strings.Cut(gateway, "@")
	identify(unpinned, edge).Refused(t, "not an immutable image reference")
	identify(gateway, strings.TrimSuffix(edge, "b")).Refused(t, "not an immutable image reference")
}

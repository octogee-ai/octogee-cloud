package release

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type object = map[string]any

const (
	packagesTool = "scripts/ci/release-packages.mjs"
	chartsTool   = "scripts/ci/release-charts.mjs"
	notices      = "THIRD_PARTY_NOTICES.md"
)

func manifest(name string) object {
	return object{
		"name": "@octogee/" + name, "version": "0.0.0", "private": true, "license": "MIT", "type": "module", "files": []string{"dist"},
		"scripts": object{"build": "tsc"}, "devDependencies": object{"typescript": "1"},
		"exports": object{".": object{"types": "./dist/index.d.ts", "default": "./dist/index.js"}},
	}
}

func packRelease(t *testing.T, tag string, core object, module string) (scripttest.Result, string) {
	t.Helper()
	root, out := t.TempDir(), t.TempDir()
	nodetest.Write(t, filepath.Join(root, packagesTool), nodetest.Read(t, scripttest.Path(packagesTool)), 0o600)
	nodetest.Write(t, filepath.Join(root, "LICENSE"), "license", 0o600)
	nodetest.Write(t, filepath.Join(root, notices), "notices", 0o600)
	for name, content := range map[string]object{"shared": manifest("shared"), "core": core, "core-testing": manifest("core-testing")} {
		source := "export const value = 1;"
		if name == "core" {
			source = module
		}
		nodetest.Write(t, filepath.Join(root, name, "package.json"), nodetest.JSON(t, content), 0o600)
		nodetest.Write(t, filepath.Join(root, name, "module.js"), source, 0o600)
		nodetest.Write(t, filepath.Join(root, name, "node_modules/.bin/tsc"), "#!/bin/sh\nmkdir -p \"$4\"\ncp module.js \"$4/index.js\"\ntouch \"$4/index.d.ts\" \"$4/other.js\"\n[ ! -f stray.js ] || cp stray.js \"$4/index.spec.js\"\n", 0o700)
	}
	if core["stray"] == true {
		nodetest.Write(t, filepath.Join(root, "core/stray.js"), "", 0o600)
	}
	return nodetest.Tool(t, filepath.Join(root, packagesTool), scripttest.Script{Args: []string{"pack", "--tag=" + tag, "--out=" + out}}), out
}

func TestPacksPackagesThatInstallOutsideThisRepository(t *testing.T) {
	core := manifest("core")
	core["dependencies"] = object{"@octogee/shared": "workspace:*", "yaml": "^2.0.0"}
	result, out := packRelease(t, "v0.4.0", core, `import "node:fs"; import "yaml/util"; import "@octogee/shared"; import "./other.js";`)
	result.Succeeded(t)
	published := nodetest.Decode[object](t, nodetest.Read(t, filepath.Join(out, "stage/core/package.json")))
	if published["version"] != "0.4.0" || nodetest.JSON(t, published["dependencies"]) != `{"@octogee/shared":"0.4.0","yaml":"^2.0.0"}` {
		t.Errorf("published version %v with %v", published["version"], published["dependencies"])
	}
	for _, field := range []string{"private", "scripts", "devDependencies"} {
		if _, kept := published[field]; kept {
			t.Errorf("the published manifest keeps %s", field)
		}
	}
	if packages := nodetest.Decode[[]object](t, nodetest.Read(t, filepath.Join(out, "packages.json"))); len(packages) != 3 {
		t.Errorf("packed %v", packages)
	}
	changed := func(change func(object)) object {
		core := manifest("core")
		change(core)
		return core
	}
	for name, test := range map[string]struct {
		tag, module string
		core        object
		reason      string
	}{
		"candidate tag":       {"v0.2.0-rc.1", "", manifest("core"), "release tag looks like"},
		"local dependency":    {"v0.4.0", "", changed(func(m object) { m["dependencies"] = object{"other": "file:../other"} }), "only resolves inside this repository"},
		"unpublished sibling": {"v0.4.0", "", changed(func(m object) { m["dependencies"] = object{"@octogee/scripts": "workspace:*"} }), "not in the published set"},
		"untyped export":      {"v0.4.0", "", changed(func(m object) { m["exports"] = object{".": object{"default": "./dist/index.js"}} }), "both types and default"},
		"source export": {"v0.4.0", "", changed(func(m object) {
			m["exports"] = object{".": object{"types": "./src/index.ts", "default": "./dist/index.js"}}
		}), "points outside dist"},
		"missing export": {"v0.4.0", "", changed(func(m object) {
			m["exports"] = object{".": object{"types": "./dist/gone.d.ts", "default": "./dist/index.js"}}
		}), "missing dist/gone.d.ts"},
		"no license":        {"v0.4.0", "", changed(func(m object) { delete(m, "license") }), "names no license"},
		"source files":      {"v0.4.0", "", changed(func(m object) { m["files"] = []string{"dist", "src"} }), "exactly its dist directory"},
		"packed test":       {"v0.4.0", "", changed(func(m object) { m["stray"] = true }), "unexpected dist/index.spec.js"},
		"undeclared import": {"v0.4.0", `import x from "yaml";`, manifest("core"), "dist/index.js imports yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			result, _ := packRelease(t, test.tag, test.core, test.module)
			result.Refused(t, test.reason)
		})
	}
}

func TestPublishesOnlyWhatAnEarlierRunDidNot(t *testing.T) {
	packages, charts := t.TempDir(), t.TempDir()
	for name, out := range map[string]string{"packages.json": packages, "charts.json": charts} {
		nodetest.Write(t, filepath.Join(out, name), `[{"name":"first","version":"0.4.0","tarball":"first.tgz","archive":"first.tgz"},{"name":"second","version":"0.4.0","tarball":"second.tgz","archive":"second.tgz"},{"name":"third","version":"0.4.0","tarball":"third.tgz","archive":"third.tgz"}]`, 0o600)
	}
	for registry, test := range map[string]struct {
		tool, command, out string
		missing, broken    string
		look, push, extra  string
		args               []string
	}{
		"npm":     {packagesTool, "npm", packages, "npm error code E404", "npm error code E500", "view", "publish", "--access public --provenance", nil},
		"dry run": {packagesTool, "npm", packages, "npm error code E404", "npm error code E500", "view", "publish", "--dry-run --tag dry-run", []string{"--dry-run"}},
		"charts":  {chartsTool, "helm", charts, "ghcr.io/octogee-ai/octogee-cloud/charts/second:0.4.0: not found", "denied: requested access to the resource is denied", "show", "push", "oci://ghcr.io/octogee-ai/octogee-cloud/charts", nil},
	} {
		t.Run(registry, func(t *testing.T) {
			held := map[string]bool{"first": true}
			publish := func(lookup, interrupted string) scripttest.Result {
				return nodetest.Tool(t, test.tool, scripttest.Script{
					Args: append([]string{"publish", "--out=" + test.out}, test.args...),
					Tools: map[string]func(scripttest.Call) scripttest.Reply{test.command: func(call scripttest.Call) scripttest.Reply {
						artifact := regexp.MustCompile("first|second|third").FindString(call.String())
						switch {
						case call.Args[0] == test.look && held[artifact]:
							return scripttest.Out(`"0.4.0"`)
						case call.Args[0] == test.look:
							return scripttest.Fail(lookup)
						}
						held[artifact] = held[artifact] || !call.Has("--dry-run")
						if artifact == interrupted {
							return scripttest.Fail("interrupted")
						}
						return scripttest.Reply{}
					}},
				})
			}
			publish(test.broken, "").Refused(t, test.broken).Never(t, test.push)
			result := publish(test.missing, "").Succeeded(t)
			result.Never(t, test.push+" first.tgz")
			result.Ordered(t, test.push+" second.tgz", test.push+" third.tgz")
			for _, call := range result.Matching(" " + test.push + " ") {
				if !strings.Contains(call.String(), test.extra) || strings.Contains(call.String(), "--provenance") == (registry == "dry run") && registry != "charts" {
					t.Errorf("published with %s", call)
				}
			}
			held = map[string]bool{"first": true}
			publish(test.missing, "second").Refused(t).Never(t, test.push+" third.tgz")
			retry := publish(test.missing, "").Succeeded(t)
			if again := len(retry.Matching(test.push+" second.tgz")) > 0; again != (registry == "dry run") || len(retry.Matching(test.push+" third.tgz")) != 1 {
				t.Errorf("the retry ran %v", retry.Calls)
			}
		})
	}
}

func TestPackagedChartsInstallTheImagesOfTheRelease(t *testing.T) {
	out := t.TempDir()
	placeholder := nodetest.Tool(t, chartsTool, scripttest.Script{Args: []string{"placeholder-manifest"}}).Succeeded(t).Stdout
	release := nodetest.Decode[struct {
		SHA, Registry string
		Images        map[string]struct{ Digest string }
	}](t, placeholder)
	seen := map[string]string{}
	for name, image := range release.Images {
		if other, taken := seen[image.Digest]; taken {
			t.Errorf("%s and %s share a placeholder digest", name, other)
		}
		seen[image.Digest] = name
	}
	pack := func(manifest string) scripttest.Result {
		return nodetest.Tool(t, chartsTool, scripttest.Script{Args: []string{"package", "--tag=v0.4.0", "--manifest=" + nodetest.File(t, "manifest.json", manifest), "--out=" + out}})
	}
	pack(placeholder).Succeeded(t)
	parse := `import { readFileSync } from "node:fs"; import { parse } from "yaml"; console.log(JSON.stringify(parse(readFileSync(process.argv[1], "utf8"))));`
	values := func(chart string) (object, string) {
		path := filepath.Join(out, "stage/charts", chart, "values.yaml")
		result := scripttest.Script{Path: nodetest.Binary(t), Args: []string{"--input-type=module", "-e", parse, path}, Dir: scripttest.Path("scripts")}.Run(t).Succeeded(t)
		return nodetest.Decode[object](t, result.Stdout), nodetest.Read(t, path)
	}
	at := func(values object, path string) any {
		var value any = values
		for _, key := range strings.Split(path, "/") {
			value = value.(object)[key]
		}
		return value
	}
	service := func(name string) object {
		return object{"repository": release.Registry + "/" + name, "tag": "v0.4.0", "digest": release.Images[name].Digest}
	}
	pinned := func(name string) string { return release.SHA[:7] + "@" + release.Images[name].Digest }
	for chart, expected := range map[string]object{
		"octogee": {
			"global/computer/bridge/image": service("vm-bridge"), "octogee-api/image": service("octogee-api"), "llmBroker/image": service("llm-broker"),
			"gateway-edge/router/image": service("gateway-router"), "provisioningService/image": service("provisioning-service"), "npmCacheProxy/image": service("npm-cache-proxy"),
			"mattermostCallbackRouter/image": service("mattermost-callback-router"), "glm-controller/image": service("glm-controller"),
			"glm-controller/platformRelease/sourceSha":           release.SHA,
			"glm-controller/platformRelease/gatewayImageTag":     pinned("octogee-gateway"),
			"glm-controller/platformRelease/builderImageTag":     pinned("octogee-gateway-builder"),
			"glm-controller/platformRelease/gatewayEdgeImageTag": pinned("gateway-edge"),
			"glm-controller/platformRelease/openclawSourceSha":   nodetest.Decode[object](t, nodetest.Read(t, scripttest.Path("gateway/openclaw-tarball/current.json")))["sourceSha"],
		},
		"octogee-gateway": {"image/repository": release.Registry + "/octogee-gateway", "imageTag": pinned("octogee-gateway"), "gatewayEdge/image/tag": pinned("gateway-edge")},
	} {
		stamped, text := values(chart)
		for path, want := range expected {
			got := at(stamped, path)
			if fields, nested := want.(object); nested {
				for field, value := range fields {
					if at(stamped, path+"/"+field) != value {
						t.Errorf("%s sets %s to %v, want %v", chart, path, got, want)
					}
				}
			} else if got != want {
				t.Errorf("%s sets %s to %v, want %v", chart, path, got, want)
			}
		}
		for _, line := range strings.Split(nodetest.Read(t, scripttest.Path("charts", chart, "values.yaml")), "\n") {
			if comment := strings.TrimSpace(line); strings.HasPrefix(comment, "#") && !strings.Contains(text, comment) {
				t.Errorf("%s lost the comment %q", chart, comment)
			}
		}
	}
	pack(strings.Replace(placeholder, release.Images["octogee-gateway-builder"].Digest, "latest", 1)).Refused(t, "no index digest for octogee-gateway-builder")
	pack(strings.Replace(placeholder, release.SHA, "abc1234", 1)).Refused(t, "no full commit SHA")
}

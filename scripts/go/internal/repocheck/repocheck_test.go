package repocheck

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
)

func problems(t *testing.T, root string) []string {
	t.Helper()
	repository, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, name := range slices.Sorted(maps.Keys(Checks)) {
		broken, err := Checks[name](repository)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, problem := range broken {
			found = append(found, name+": "+problem)
		}
	}
	return found
}

func TestRepository(t *testing.T) {
	for _, problem := range problems(t, "../../../..") {
		t.Error(problem)
	}
}

const image = "@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa"

func follow(ecosystem string, directories ...string) string {
	return "  - package-ecosystem: " + ecosystem + "\n    directories: [" + strings.Join(directories, ", ") + "]\n"
}

func checkout(t *testing.T, changes map[string]string) string {
	t.Helper()
	files := map[string]string{
		"package.json":                    `{"packageManager":"pnpm@12.23.0"}`,
		"pnpm-workspace.yaml":             "packages:\n  - core\n  - shar*\n\nminimumReleaseAge: 10080\n\nallowBuilds:\n  esbuild: true\n",
		"pnpm-lock.yaml":                  "",
		"osv-scanner.toml":                "",
		"renderer/Cargo.toml":             "[package]",
		"tests/fixtures/app/package.json": `{"dependencies":{"left-pad":"1.0.0"}}`,
		"seeds/package.json":              `{"dependencies":{"vite":"^8.0.0"}}`,
		"deploy/Dockerfile":               "FROM golang:1.27.5-alpine" + image + " AS build\nFROM build\nFROM scratch\n",

		".github/dependabot.yml": "updates:\n" + follow("npm", "/", "/seeds") + follow("github-actions", "/", "/.github/actions/*") + follow("cargo", "/renderer") +
			follow("docker", "/deploy", "/"+strings.Join(services, ", /")),
		".github/workflows/ci.yml":         "jobs:\n  a:\n    steps:\n      - uses: actions/checkout@v6\n",
		".github/actions/setup/action.yml": "runs:\n  steps:\n    - name: Go\n      uses: actions/setup-go@v6\n",
		".github/actions/local/action.yml": "runs:\n  steps:\n    - uses: ./.github/actions/setup\n",
		".dockerignore":                    "# contexts\n.git\n**/dist\n!core/src/\n**/.env\n**/.env.*\n**/secrets\ngha-creds-*.json\n",
		"AGENTS.md":                        "See [the guide](docs/guide.md#start) and [the site](https://example.com).",
		"docs/guide.md":                    "[Back](../AGENTS.md) ![missing](picture.png)\n```\n[sample](nowhere.md)\n```\n",

		"templates/tiers/default/AGENTS.md":           "## Builder Notes",
		"templates/claws/project/workspace/AGENTS.md": "## Project Notes",
		"templates/claws/coach/workspace/AGENTS.md":   "Coach",

		"scripts/lib/component-imports.json": `{"libraries":["core","shared"],"exceptions":["scripts/old.mjs -> shared"]}`,
		"scripts/old.mjs":                    `import "../shared/types/plan.js";`,
		"scripts/package.json":               `{"name":"@octogee/scripts","dependencies":{"@octogee/core":"workspace:*"}}`,
		"scripts/tool.ts":                    `import { load } from "@octogee/core/config"; import "./old.mjs"; import type { A } from "@octogee/scripts/a";`,
		"core/package.json":                  `{"name":"@octogee/core","exports":{"./config":{}},"dependencies":{"express":"^5.0.0"},"devDependencies":{"vitest":"^5.0.0","firebase-admin":"^14.0.0"}}`,
		"core/src/config.ts":                 `import express from "express";`,
		"core/src/config.spec.ts":            `import { it } from "vitest"; import "firebase-admin/firestore";`,
		"core-testing/src/store.ts":          `import "firebase-admin/firestore";`,
		"shared/package.json":                `{"name":"@octogee/shared","peerDependencies":{"firebase-admin":"^14.0.0"},"peerDependenciesMeta":{"firebase-admin":{"optional":true}}}`,
		"shared/types/plan.ts":               `import { b } from "./b.js"; import { join } from "node:path";`,
	}
	for _, service := range services {
		files[service+"/package.json"] = `{"name":"@octogee/` + service + `"}`
		files[service+"/go/go.mod"] = "module example.com/" + service + "\n\nreplace example.com/core => ../../core/go\n"
		files[service+"/Dockerfile"] = "FROM golang:1.27.5-alpine" + image + " AS builder\nCOPY core/go/go.mod ./core/\nCOPY --chown=1000 \\\n  " + service + "/go/ ./\n" +
			"FROM gcr.io/distroless/static-debian12:nonroot" + image + "\nCOPY --from=builder /out/service /service\nUSER 1000:1000\n"
	}
	maps.Copy(files, changes)
	root := t.TempDir()
	for file, content := range files {
		path := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestEachRule(t *testing.T) {
	root := checkout(t, nil)
	if found := problems(t, root); len(found) > 0 {
		t.Fatalf("a valid checkout is refused:\n%s", strings.Join(found, "\n"))
	}
	for _, file := range []string{"pnpm-workspace.yaml", "llm-broker/Dockerfile", ".dockerignore"} {
		content, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		windows := checkout(t, map[string]string{file: strings.ReplaceAll(string(content), "\n", "\r\n")})
		if found := problems(t, windows); len(found) > 0 {
			t.Errorf("%s with CRLF line ends is refused: %q", file, found)
		}
	}
	long := strings.Repeat("x", 4501)
	for name, test := range map[string]struct {
		file, content string
		want          string
	}{
		"library by path":             {"scripts/tool.ts", `import type { A } from "../core/dist/a.js";`, "component imports: scripts/tool.ts -> core:"},
		"component by path":           {"core/src/config.ts", `const a = await import("../../scripts/tool.js");`, "component imports: core/src/config.ts -> scripts:"},
		"component by package":        {"core/src/config.ts", `export * from "@octogee/scripts/tool";`, "component imports: core/src/config.ts -> scripts (package):"},
		"component by require":        {"core/src/config.cjs", `require("@octogee/scripts/tool")`, "component imports: core/src/config.cjs -> scripts (package):"},
		"component by mock":           {"core/src/config.spec.ts", `vi.mock("../../scripts/tool.js", () => ({}))`, "component imports: core/src/config.spec.ts -> scripts:"},
		"file outside the repository": {"scripts/tool.ts", `import "../../product/a.js";`, "component imports: scripts/tool.ts -> (outside the repository):"},
		"finished exception":          {"scripts/old.mjs", ``, "component imports: scripts/old.mjs -> shared: this exception no longer occurs"},
		"Firebase in platform code":   {"scripts/tool.ts", `const a = await import("firebase-admin/auth");`, "component imports: scripts/tool.ts loads the test-only package firebase-admin"},
		"test framework in core":      {"core/src/config.ts", `import { vi } from "vitest";`, "component imports: core/src/config.ts loads the test-only package vitest"},
		"package in shared types":     {"shared/types/plan.ts", `import { z } from "zod";`, "component imports: shared/types/plan.ts imports zod;"},

		"unpinned pnpm":            {"package.json", `{"packageManager":"pnpm@12"}`, "dependency manifests: package.json must pin"},
		"npm workspaces":           {"package.json", `{"packageManager":"pnpm@12.23.0","workspaces":["core"]}`, "dependency manifests: package.json must pin"},
		"no release age":           {"pnpm-workspace.yaml", "\nallowBuilds:\n", "dependency manifests: pnpm-workspace.yaml has no minimumReleaseAge"},
		"young releases":           {"pnpm-workspace.yaml", "minimumReleaseAge: 1440\n\nallowBuilds:\n", "dependency manifests: pnpm-workspace.yaml installs releases younger"},
		"any install script":       {"pnpm-workspace.yaml", "minimumReleaseAge: 10080\n", "dependency manifests: pnpm-workspace.yaml does not name"},
		"published internal":       {"scripts/package.json", `{"name":"@octogee/scripts","dependencies":{"@octogee/core":"^1.0.0"}}`, "dependency manifests: scripts/package.json dependencies.@octogee/core must be workspace:*"},
		"outside package":          {"scripts/package.json", `{"name":"@octogee/scripts","dependencies":{"a":"file:../../product/a"}}`, "dependency manifests: scripts/package.json dependencies.a comes from outside"},
		"absolute package":         {"scripts/package.json", `{"name":"@octogee/scripts","dependencies":{"a":"file:/opt/a"}}`, "dependency manifests: scripts/package.json dependencies.a comes from outside"},
		"second test runner":       {"scripts/package.json", `{"name":"@octogee/scripts","devDependencies":{"@jest/globals":"1"}}`, "dependency manifests: scripts/package.json devDependencies.@jest/globals adds"},
		"installed Firebase":       {"scripts/package.json", `{"name":"@octogee/scripts","optionalDependencies":{"firebase-functions":"7"}}`, "dependency manifests: scripts/package.json optionalDependencies.firebase-functions installs"},
		"required Firebase peer":   {"shared/package.json", `{"name":"@octogee/shared","peerDependencies":{"firebase-admin":"14"}}`, "dependency manifests: shared/package.json peerDependencies.firebase-admin installs"},
		"test package in core":     {"core/package.json", `{"name":"@octogee/core","dependencies":{"supertest":"7"}}`, "dependency manifests: core/package.json dependencies.supertest installs"},
		"test export from core":    {"core/package.json", `{"name":"@octogee/core","exports":{"./testing/store":{}}}`, "dependency manifests: core/package.json exports ./testing/store"},
		"second lockfile":          {"core/package-lock.json", "{}", "dependency manifests: core/package-lock.json:"},
		"committed build output":   {"core/dist/index.js", "", "dependency manifests: core/dist/index.js:"},
		"service as a package":     {"llm-broker/package.json", `{"name":"@octogee/llm-broker","peerDependencies":{"@octogee/platform-api":"*"}}`, "service boundary: llm-broker/package.json depends on platform-api"},
		"service in an image":      {"llm-broker/Dockerfile", "FROM scratch\nADD --chown=node core/a ./fleet-controller/go.mod ./\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies ./fleet-controller/go.mod"},
		"service in a JSON copy":   {"llm-broker/Dockerfile", "FROM scratch\nCOPY --chown=1 [\"fleet-controller/go.mod\", \"./\"]\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies fleet-controller/go.mod"},
		"whole repository":         {"llm-broker/Dockerfile", "FROM scratch\nCOPY . .\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies ."},
		"services by pattern":      {"llm-broker/Dockerfile", "FROM scratch\nCOPY */go.mod ./\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies */go.mod"},
		"user below a comment":     {"llm-broker/Dockerfile", "FROM scratch\nUSER 1000\n# next \\\nUSER root\n", "images: llm-broker/Dockerfile does not end as a non-root user"},
		"comment in a command":     {"llm-broker/Dockerfile", "FROM scratch\nCOPY core/a \\\n  # and\n  fleet-controller/go.mod ./\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies fleet-controller/go.mod"},
		"service by another path":  {"llm-broker/Dockerfile", "FROM scratch\nCOPY core/../fleet-controller/go.mod ./\nUSER 1000\n", "service boundary: llm-broker/Dockerfile copies core/../fleet-controller/go.mod"},
		"service as a Go module":   {"llm-broker/go/go.mod", "replace example.com/api => ../../platform-api/go\n", "service boundary: llm-broker/go/go.mod replaces a module with platform-api"},
		"credential in a context":  {".dockerignore", "**/.env\n**/.env.*\ngha-creds-*.json\n", "build context: .dockerignore lets **/secrets"},
		"credential let back in":   {".dockerignore", "**/.env\n!**/.env\n**/.env.*\n**/secrets\ngha-creds-*.json\n", "build context: .dockerignore lets **/.env into"},
		"directory let back in":    {".dockerignore", "**/.env\n**/.env.*\n**/secrets\ngha-creds-*.json\n!core/src/\n", "build context: .dockerignore lets **/.env into"},
		"stale context entry":      {".dockerignore", "**/.env\n**/.env.*\n**/secrets\ngha-creds-*.json\nremoved/**\n", "build context: .dockerignore names removed"},
		"image without a digest":   {"deploy/Dockerfile", "FROM node:26-slim AS base\nFROM base\n", "images: deploy/Dockerfile builds from node:26-slim without"},
		"service run as root":      {"llm-broker/Dockerfile", "FROM scratch AS a\nUSER 1000\nFROM scratch\n", "images: llm-broker/Dockerfile does not end as a non-root user"},
		"service named root":       {"llm-broker/Dockerfile", "FROM scratch\nUSER root\n", "images: llm-broker/Dockerfile does not end as a non-root user"},
		"root with a group":        {"llm-broker/Dockerfile", "FROM scratch\nUSER 1000\nuser\t root:1000\n", "images: llm-broker/Dockerfile does not end as a non-root user"},
		"root by number":           {"llm-broker/Dockerfile", "FROM scratch\nUSER 1000\nUSER 0:1000\n", "images: llm-broker/Dockerfile does not end as a non-root user"},
		"Node for one platform":    {"llm-broker/Dockerfile", "FROM --platform=linux/amd64 node:26" + image + "\nUSER 1000\n", "images: llm-broker/Dockerfile puts Node"},
		"Node in a Go service":     {"llm-broker/Dockerfile", "FROM node:26" + image + "\nUSER 1000\n", "images: llm-broker/Dockerfile puts Node"},
		"second npm patch":         {"deploy/build.sh", "patch -p1 < npm-12.2.1.patch", "images: deploy/build.sh patches npm"},
		"emulator spec":            {"core/src/a.emulator.spec.ts", "", "source conventions: core/src/a.emulator.spec.ts:"},
		"narrative comment":        {"core/src/config.ts", "\n// WHY: the old way broke", "source conventions: core/src/config.ts:2 narrates"},
		"broken link":              {"docs/guide.md", "[gone](gone.md#top)", "documentation: docs/guide.md links to gone.md"},
		"broken titled link":       {"docs/guide.md", `[gone](gone.md "Title")`, "documentation: docs/guide.md links to gone.md"},
		"long repository guide":    {"AGENTS.md", long[:1025], "documentation: AGENTS.md has 1025 bytes"},
		"long default template":    {"templates/tiers/default/AGENTS.md", long, "workspace templates: templates/tiers/default/AGENTS.md has 4501"},
		"long project template":    {"templates/claws/project/workspace/AGENTS.md", long[:2201], "workspace templates: templates/claws/project/workspace/AGENTS.md has 2201"},
		"long coach template":      {"templates/claws/coach/workspace/AGENTS.md", long[:1501], "workspace templates: templates/claws/coach/workspace/AGENTS.md has 1501"},
		"repeated tool guide":      {"templates/tiers/default/AGENTS.md", "## Tools\n", "workspace templates: templates/tiers/default/AGENTS.md repeats"},
		"unfilled placeholder":     {"templates/claws/coach/workspace/AGENTS.md", "Hi {{name}}", "workspace templates: templates/claws/coach/workspace/AGENTS.md repeats"},
		"second instruction file":  {"templates/tiers/default/TOOLS.md", "", "workspace templates: templates/tiers/default/TOOLS.md:"},
		"package on its own":       {"tools/package.json", `{"devDependencies":{"tar":"^8"}}`, "dependency updates: tools/package.json has versions that nothing updates; add /tools in npm"},
		"image on its own":         {"tools/Dockerfile", "FROM golang:1" + image, "dependency updates: tools/Dockerfile has versions that nothing updates; add /tools in docker"},
		"image as an argument":     {"tools/Dockerfile", "ARG BASE\nARG GO=golang:1\nFROM $BASE\nFROM ${GO} AS build\n", "dependency updates: tools/Dockerfile has versions that nothing updates; add /tools in docker"},
		"image from a caller":      {"deploy/Dockerfile", "ARG BASE\nFROM ${BASE} AS base\nFROM base\n", "dependency updates: .github/dependabot.yml follows docker in /deploy, which has none"},
		"action on its own":        {"tools/action.yml", "steps:\n  - uses: 'a/b/c@v1'", "dependency updates: tools/action.yml has versions that nothing updates; add /tools in github-actions"},
		"crate on its own":         {"tools/Cargo.toml", "", "dependency updates: tools/Cargo.toml has versions that nothing updates; add /tools in cargo"},
		"updates for nothing":      {".github/dependabot.yml", "updates:\n" + follow("cargo", "/renderer", "/gone"), "dependency updates: .github/dependabot.yml follows cargo in /gone, which has none"},
		"updates of local actions": {".github/actions/setup/action.yml", "steps:\n  - uses: ./a", "dependency updates: .github/dependabot.yml follows github-actions in /.github/actions/*"},
		"package without versions": {"seeds/package.json", `{"dependencies":{"a":"file:./a"}}`, "dependency updates: .github/dependabot.yml follows npm in /seeds"},
		"advisory without a limit": {"osv-scanner.toml", "[[IgnoredVulns]]\nid = \"GHSA-1\"\nreason = \"#1\"\n", "ignored advisories: osv-scanner.toml: GHSA-1 has no ignoreUntil"},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(root, test.file)
			before, err := os.ReadFile(path)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(test.content), 0o600); err != nil {
				t.Fatal(err)
			}
			found := problems(t, root)
			if err != nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, before, 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(found, func(problem string) bool { return strings.HasPrefix(problem, test.want) }) {
				t.Errorf("want %q, got:\n%s", test.want, strings.Join(found, "\n"))
			}
		})
	}
}

func TestTheWeeklyRefreshFollowsImages(t *testing.T) {
	image := map[string]string{"tools/Dockerfile": "FROM golang:1.27.5-alpine" + image, "scripts/ci/weekly-image-refresh.mjs": ""}
	if found := problems(t, checkout(t, image)); len(found) > 0 {
		t.Errorf("an image that the refresh follows is refused: %v", found)
	}
}

func TestServicesWithoutExceptions(t *testing.T) {
	for _, service := range libraryOnly {
		found := problems(t, checkout(t, map[string]string{
			"scripts/lib/component-imports.json": `{"libraries":[],"exceptions":["` + service + `/a.mjs -> scripts"]}`,
			service + "/a.mjs":                   `import "../scripts/tool.js";`,
		}))
		if !slices.ContainsFunc(found, func(problem string) bool { return strings.Contains(problem, "gets no exception") }) {
			t.Errorf("%s was given an exception", service)
		}
	}
}

func TestReadsOnlyTrackedFilesOfACheckout(t *testing.T) {
	root := checkout(t, map[string]string{"core/dist/index.js": "", ".gitignore": "dist\n"})
	for _, args := range [][]string{{"init", "--quiet"}, {"add", "."}} {
		nodetest.Git(t, root, args...)
	}
	if found := problems(t, root); len(found) > 0 {
		t.Errorf("ignored build output is reported: %v", found)
	}
}

func TestIgnoredAdvisories(t *testing.T) {
	now := time.Date(2026, 7, 24, 0, 0, 0, 0, time.UTC)
	entry := func(id, until, reason string) string {
		return "[[IgnoredVulns]]\n" + id + "\nignoreUntil = " + until + "\nreason = \"" + reason + "\"\n"
	}
	valid := entry(`id = "GHSA-1"`, "2026-09-22", "tracking #1")
	for name, test := range map[string]struct{ config, want string }{
		"nothing ignored":       {"", ""},
		"tracked for 60 days":   {valid + "[[PackageOverrides]]\nname = \"a\"\n", ""},
		"longer than 60 days":   {valid + entry(`id = "GHSA-2"`, "2026-09-23", "tracking #1"), "more than 60 days"},
		"impossible date":       {entry(`id = "GHSA-1"`, "2026-13-40", "tracking #1"), "osv-scanner.toml: toml"},
		"date inside a reason":  {"[[IgnoredVulns]]\nid = \"GHSA-1\"\nreason = \"\"\"\n#1\nignoreUntil = 2026-08-24\n\"\"\"\n", "no ignoreUntil date"},
		"later than its reason": {"[[IgnoredVulns]]\nid = \"GHSA-1\"\nreason = \"\"\"#1\nignoreUntil = 2026-08-24\n\"\"\"\nignoreUntil = 2030-01-01\n", "more than 60 days"},
		"time without a date":   {entry(`id = "GHSA-1"`, "07:32:00", "tracking #1"), "no ignoreUntil date"},
		"date with a time":      {entry(`id = "GHSA-1"`, "2026-09-22T23:59:59Z", "tracking #1"), "no ignoreUntil date"},
		"single quotes":         {"[[IgnoredVulns]]\nid = 'GHSA-1'\nignoreUntil = 2026-08-24\nreason = '#1'\n", ""},
		"date in quotes":        {entry(`id = "GHSA-1"`, `"2026-08-24"`, "tracking #1"), "no ignoreUntil date"},
		"no advisory":           {entry("", "2026-08-24", "tracking #1"), "has no id"},
		"blank advisory":        {entry(`id = "  "`, "2026-08-24", "tracking #1"), "has no id"},
		"spaced table":          {"[[ IgnoredVulns ]]\nid = \"GHSA-1\"\nreason = \"#1\"\n", "no ignoreUntil date"},
		"inline table":          {`IgnoredVulns = [{ id = "GHSA-1", reason = "#1" }]`, "no ignoreUntil date"},
		"commented out":         {"# [[IgnoredVulns]]\n", ""},
		"no issue":              {entry(`id = "GHSA-1"`, "2026-08-24", "later"), "cites an issue"},
		"commented fields":      {"[[IgnoredVulns]]\nid = \"GHSA-1\" # a\nignoreUntil = 2026-08-24 # b\nreason = \"#1\" # c\n", ""},
		"date of another table": {"[[IgnoredVulns]]\nid = \"GHSA-1\"\nreason = \"#1\"\n[other]\nignoreUntil = 2026-08-24\n", "no ignoreUntil date"},
		"id from another entry": {"[[IgnoredVulns]]\nignoreUntil = 2026-08-24\nreason = \"#1\"\n" + valid, "has no id"},
	} {
		found := IgnoredAdvisories(test.config, now)
		if test.want == "" && len(found) != 0 || test.want != "" && (len(found) != 1 || !strings.Contains(found[0], test.want)) {
			t.Errorf("%s: got %v, want %q", name, found, test.want)
		}
	}
}

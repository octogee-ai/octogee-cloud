import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { describe, expect, it } from "vitest";

const cloudRoot = resolve(import.meta.dirname, "../..");

const TOP_LEVEL_PACKAGES = [
  "core",
  "core-testing",
  "fleet-controller",
  "gateway-edge",
  "gateway-supervisor",
  "llm-broker",
  "platform-api",
  "provisioning-service",
  "scripts",
  "shared",
  "tests",
] as const;

const BANNED_TEST_RUNNERS = ["jest", "ts-jest", "mocha"];

function walkFiles(dir: string, predicate: (filePath: string) => boolean, skipDirs: ReadonlySet<string>): string[] {
  const results: string[] = [];
  if (!existsSync(dir)) return results;
  for (const entry of readdirSync(dir)) {
    if (skipDirs.has(entry)) continue;
    const full = join(dir, entry);
    const stat = statSync(full);
    if (stat.isDirectory()) {
      results.push(...walkFiles(full, predicate, skipDirs));
    } else if (predicate(full)) {
      results.push(full);
    }
  }
  return results;
}

function readJson(filePath: string): Record<string, unknown> {
  return JSON.parse(readFileSync(filePath, "utf8")) as Record<string, unknown>;
}

describe("repository conventions", () => {
  it("uses pnpm workspaces with a single root pnpm-lock.yaml and @octogee/* naming", () => {
    const rootPkg = readJson(join(cloudRoot, "package.json"));
    expect(rootPkg.workspaces).toBeUndefined();
    expect(rootPkg.packageManager).toMatch(/^pnpm@/);
    expect(existsSync(join(cloudRoot, "pnpm-workspace.yaml"))).toBe(true);
    expect(existsSync(join(cloudRoot, "pnpm-lock.yaml"))).toBe(true);
    expect(existsSync(join(cloudRoot, "package-lock.json"))).toBe(false);

    for (const pkgDir of TOP_LEVEL_PACKAGES) {
      const manifest = readJson(join(cloudRoot, pkgDir, "package.json"));
      expect(manifest.name, `${pkgDir}/package.json`).toMatch(/^@octogee\//);
      expect(existsSync(join(cloudRoot, pkgDir, "package-lock.json")), `${pkgDir}/package-lock.json`).toBe(false);
    }
  });

  it("uses Vitest only and keeps emulator specs out of the platform repository", () => {
    const skip = new Set(["node_modules", "dist", ".git", "vendor"]);
    const manifests = walkFiles(cloudRoot, (file) => file.endsWith("/package.json"), skip);
    const bannedRunnerUsage: string[] = [];

    for (const manifestPath of manifests) {
      const manifest = readJson(manifestPath);
      for (const section of ["dependencies", "devDependencies", "peerDependencies", "optionalDependencies"]) {
        const deps = (manifest[section] ?? {}) as Record<string, unknown>;
        for (const dep of Object.keys(deps)) {
          if (BANNED_TEST_RUNNERS.includes(dep) || dep.startsWith("@jest/")) {
            bannedRunnerUsage.push(`${relative(cloudRoot, manifestPath)} ${section}.${dep}`);
          }
        }
      }
    }

    const emulatorSpecs = walkFiles(cloudRoot, (file) => file.endsWith(".emulator.spec.ts"), skip)
      .map((file) => relative(cloudRoot, file));

    expect(bannedRunnerUsage).toEqual([]);
    expect(emulatorSpecs).toEqual([]);
  });

  it("keeps shared/types leaf modules free of third-party imports", () => {
    const skip = new Set(["node_modules", "dist", ".git"]);
    const typeFiles = walkFiles(
      join(cloudRoot, "shared/types"),
      (file) => file.endsWith(".ts") && !file.endsWith(".spec.ts") && !file.endsWith(".test.ts"),
      skip,
    );
    const importRe = /(?:from|import)\s+["']([^"']+)["']/g;
    const violations: string[] = [];

    for (const filePath of typeFiles) {
      const source = readFileSync(filePath, "utf8");
      for (const match of source.matchAll(importRe)) {
        const specifier = match[1]!;
        if (!specifier.startsWith(".") && !specifier.startsWith("node:")) {
          violations.push(`${relative(cloudRoot, filePath)} -> ${specifier}`);
        }
      }
    }

    expect(violations).toEqual([]);
  });

  it("forbids narrative WHY and added-for comments in non-test source files", () => {
    const skip = new Set(["node_modules", "dist", ".git", "vendor", "__tests__", "fixtures"]);
    const sourceFiles = walkFiles(
      cloudRoot,
      (file) => (file.endsWith(".ts") || file.endsWith(".mjs")) && !file.endsWith(".spec.ts") && !file.endsWith(".test.ts"),
      skip,
    );
    const narrativeRe = /\/\/\s*(?:WHY:|added for )/g;
    const violations: string[] = [];

    for (const filePath of sourceFiles) {
      const source = readFileSync(filePath, "utf8");
      for (const match of source.matchAll(narrativeRe)) {
        const line = source.slice(0, match.index).split("\n").length;
        violations.push(`${relative(cloudRoot, filePath)}:${line}`);
      }
    }

    expect(violations).toEqual([]);
  });

  it("keeps relative file links in root and docs markdown valid", () => {
    const skip = new Set(["node_modules", "dist", ".git"]);
    const docFiles = [
      ...["AGENTS.md", "README.md", "CONTRIBUTING.md"]
        .map((name) => join(cloudRoot, name))
        .filter((file) => existsSync(file)),
      ...walkFiles(join(cloudRoot, "docs"), (file) => file.endsWith(".md"), skip),
    ];
    const linkRe = /(?<!!)\[[^\]]+\]\(([^)#\s]+)(?:#[^)\s]*)?\)/g;
    const broken: string[] = [];

    for (const filePath of docFiles) {
      const stripped = readFileSync(filePath, "utf8").replace(/```[\s\S]*?```/g, "");
      for (const match of stripped.matchAll(linkRe)) {
        const target = match[1]!;
        if (/^(?:https?:|mailto:|file:|#)/.test(target)) continue;
        const resolved = resolve(dirname(filePath), target);
        if (!existsSync(resolved)) {
          broken.push(`${relative(cloudRoot, filePath)} -> ${target}`);
        }
      }
    }

    expect(broken).toEqual([]);
  });

  it("keeps AGENTS.md concise within the ablated context budget", () => {
    const size = statSync(join(cloudRoot, "AGENTS.md")).size;
    expect(size).toBeLessThanOrEqual(1024);
  });

  it("enforces single-file ablated AGENTS.md budgets across tier and claw templates", () => {
    const defaultAgentsPath = join(cloudRoot, "templates/tiers/default/AGENTS.md");
    const defaultAgentsBody = readFileSync(defaultAgentsPath, "utf8");
    expect(Buffer.byteLength(defaultAgentsBody, "utf8")).toBeLessThanOrEqual(4500);
    expect(existsSync(join(cloudRoot, "templates/tiers/default/TOOLS.md"))).toBe(false);

    const projectClawAgentsPath = join(cloudRoot, "templates/claws/project/workspace/AGENTS.md");
    const projectClawAgentsBody = readFileSync(projectClawAgentsPath, "utf8");
    expect(Buffer.byteLength(projectClawAgentsBody, "utf8")).toBeLessThanOrEqual(2200);

    const coachClawAgentsPath = join(cloudRoot, "templates/claws/coach/workspace/AGENTS.md");
    const coachClawAgentsBody = readFileSync(coachClawAgentsPath, "utf8");
    expect(Buffer.byteLength(coachClawAgentsBody, "utf8")).toBeLessThanOrEqual(1500);

    for (const [file, body] of [
      [defaultAgentsPath, defaultAgentsBody],
      [projectClawAgentsPath, projectClawAgentsBody],
      [coachClawAgentsPath, coachClawAgentsBody],
    ] as const) {
      expect(body, file).not.toContain("TOOLS.md");
      expect(body, file).not.toMatch(/^## Tools\s*$/m);
      expect(body, file).not.toContain("{{");
    }
    expect(defaultAgentsBody).toContain("## Builder Notes");
    expect(projectClawAgentsBody).toContain("## Project Notes");
  });

  it("pins immutable legacy runtime paths and chart names", () => {
    const gatewayDockerfile = readFileSync(join(cloudRoot, "gateway/Dockerfile"), "utf8");
    expect(gatewayDockerfile).toContain("/octogee/scripts");
    expect(gatewayDockerfile).toContain("/octogee/scripts/secret-resolver.mjs");
    expect(existsSync(join(cloudRoot, "gateway-supervisor/go/internal/secretresolver/secretresolver.go"))).toBe(true);
    expect(existsSync(join(cloudRoot, "charts/octogee/charts/glm-controller/Chart.yaml"))).toBe(true);
    expect(existsSync(join(cloudRoot, "charts/octogee/charts/octogee-api/Chart.yaml"))).toBe(true);
  });
});

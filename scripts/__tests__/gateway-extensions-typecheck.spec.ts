import { spawnSync } from "node:child_process";
import { existsSync, readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, expect, it } from "vitest";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const PLATFORM_EXTENSIONS_ROOT = path.join(REPO_ROOT, "gateway/extensions/platform");
const BUNDLED_EXTENSIONS_ROOT = path.join(REPO_ROOT, "gateway/bundled-extensions");
const FORBIDDEN_DIRECTIVE = /@ts-(?:expect-error|ignore)\b/u;

function discoverExtensions(): string[] {
  const roots = [PLATFORM_EXTENSIONS_ROOT, BUNDLED_EXTENSIONS_ROOT];
  const dirs: string[] = [];
  for (const root of roots) {
    for (const entry of readdirSync(root, { withFileTypes: true })) {
      if (!entry.isDirectory()) continue;
      const full = path.join(root, entry.name);
      if (existsSync(path.join(full, "openclaw.plugin.json"))) dirs.push(full);
    }
  }
  return dirs.sort();
}

function listTsFiles(dir: string): string[] {
  const files: string[] = [];
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    if (entry.name === "node_modules" || entry.name === "dist") continue;
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      files.push(...listTsFiles(full));
    } else if (/\.ts$/u.test(entry.name)) {
      files.push(full);
    }
  }
  return files;
}

function resolveTscBin(): string {
  const candidates = [
    path.join(REPO_ROOT, "scripts/node_modules/.bin/tsc"),
    path.join(REPO_ROOT, "tests/node_modules/.bin/tsc"),
    path.join(REPO_ROOT, "core/node_modules/.bin/tsc"),
    path.join(REPO_ROOT, "node_modules/.bin/tsc"),
  ];
  const bin = candidates.find((candidate) => existsSync(candidate));
  if (!bin) throw new Error("TypeScript compiler binary not found in repo node_modules");
  return bin;
}

describe("gateway extensions strict TypeScript contract", () => {
  const extensions = discoverExtensions();

  it("discovers all 9 platform and bundled gateway extensions", () => {
    expect(extensions.map((dir) => path.basename(dir)).sort()).toEqual([
      "octogee-identity-tools",
      "octogee-access-tools",
      "octogee-activity-tools",
      "octogee-broker-tools",
      "octogee-chat-tools",
      "octogee-status-tools",
      "octogee-voice-tools",
      "octogee-web-tools",
      "octogee-workspace-tools",
    ].sort());
  });

  it("contains zero @ts-expect-error or @ts-ignore directives in any extension", () => {
    const violations: string[] = [];
    for (const dir of extensions) {
      for (const file of listTsFiles(dir)) {
        const content = readFileSync(file, "utf8");
        if (FORBIDDEN_DIRECTIVE.test(content)) {
          violations.push(path.relative(REPO_ROOT, file));
        }
      }
    }
    expect(violations).toEqual([]);
  });

  it("keeps extension directories free of dangling tsconfig extends for Docker esbuild", () => {
    const violations: string[] = [];
    for (const dir of extensions) {
      const localTsconfig = path.join(dir, "tsconfig.json");
      if (!existsSync(localTsconfig)) continue;
      if (path.basename(dir) === "octogee-identity-tools") {
        violations.push(`${path.relative(REPO_ROOT, localTsconfig)} (unstripped bundled extension tsconfig)`);
        continue;
      }
      const parsed = JSON.parse(readFileSync(localTsconfig, "utf8")) as { extends?: unknown };
      if (parsed.extends !== undefined) {
        violations.push(`${path.relative(REPO_ROOT, localTsconfig)} (dangling extends: ${String(parsed.extends)})`);
      }
    }
    expect(violations).toEqual([]);
  });

  it("passes strict tsc --noEmit for every gateway extension", () => {
    const tsc = resolveTscBin();
    const failures: string[] = [];
    for (const dir of extensions) {
      const tsconfig = path.join(REPO_ROOT, "gateway/extension-sdk-types/tsconfigs", `${path.basename(dir)}.json`);
      expect(existsSync(tsconfig), `missing ${path.relative(REPO_ROOT, tsconfig)}`).toBe(true);
      const result = spawnSync(tsc, ["--noEmit", "--pretty", "false", "-p", tsconfig], {
        cwd: REPO_ROOT,
        encoding: "utf8",
      });
      if (result.error) throw result.error;
      if (result.status !== 0) {
        failures.push(`${path.basename(dir)}:\n${result.stdout}\n${result.stderr}`);
      }
    }
    expect(failures).toEqual([]);
  }, 60_000);
});

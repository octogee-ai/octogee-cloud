import { describe, it, expect } from "vitest";
import { existsSync, readdirSync, readFileSync } from "fs";
import path from "path";

const platformRoot = path.resolve(__dirname, "../..");
const entrypoint = readFileSync(
  path.join(platformRoot, "gateway/entrypoint.sh"),
  "utf8",
);
const gatewayBootGoDir = path.join(platformRoot, "gateway-supervisor/go/internal/gatewayboot");
const bootSources = [
  entrypoint,
  ...readdirSync(gatewayBootGoDir)
    .filter((name) => name.endsWith(".go") && !name.endsWith("_test.go"))
    .sort()
    .map((name) => readFileSync(path.join(gatewayBootGoDir, name), "utf8")),
].join("\n");
const mainGo = readFileSync(
  path.join(platformRoot, "gateway-supervisor/go/main.go"),
  "utf8",
);
const dockerfile = readFileSync(
  path.join(platformRoot, "gateway/Dockerfile"),
  "utf8",
);

function entrypointScripts(): string[] {
  const re = /\/octogee\/scripts\/([A-Za-z0-9_.\-/]+\.(?:ts|mjs|js))\b/g;
  const out = new Set<string>();
  for (const m of bootSources.matchAll(re)) {
    const rel = `scripts/${m[1]}`;
    if (!rel.startsWith("scripts/node_modules/")) out.add(rel);
  }
  return [...out].sort();
}

function entrypointInfraGatewayScripts(): string[] {
  const re = /\/octogee\/gateway\/([A-Za-z0-9_.\-/]+\.(?:mjs|js|sh|json))\b/g;
  const out = new Set<string>();
  for (const m of bootSources.matchAll(re)) {
    out.add(`gateway/${m[1]}`);
  }
  return [...out].sort();
}

function dockerShimCoverage(): Set<string> {
  const covered = new Set<string>();
  const loopMatch = dockerfile.match(/for cmd in([\s\S]*?);\s*do/);
  if (loopMatch) {
    for (const token of loopMatch[1].replace(/\\/g, " ").trim().split(/\s+/)) {
      if (token) covered.add(`scripts/entrypoints/${token}.ts`);
    }
  }
  for (const match of dockerfile.matchAll(/\/octogee\/(scripts\/[A-Za-z0-9_.\-/]+\.(?:ts|mjs|js))\b/g)) {
    covered.add(match[1]);
  }
  return covered;
}

function registeredGoSubcommands(): Set<string> {
  const out = new Set<string>();
  for (const m of mainGo.matchAll(/"([a-z0-9-]+)"\s*:/g)) {
    out.add(m[1]);
  }
  if (mainGo.includes('subcommands["provisioner"]')) {
    out.add("provisioner");
  }
  return out;
}

function dockerInfraGatewayFiles(): Set<string> {
  const files = new Set<string>();
  for (const line of dockerfile.split("\n")) {
    if (!/^\s*COPY\b/.test(line) || !line.includes("/octogee/gateway")) continue;
    for (const tok of line.match(/\bgateway\/[A-Za-z0-9_.\-/]+/g) ?? []) {
      files.add(tok.replace(/\*$/, ""));
    }
  }
  return files;
}

const dockerShims = dockerShimCoverage();
const goSubcommands = registeredGoSubcommands();

describe("gateway entrypoint ↔ Dockerfile coverage", () => {
  it("delegates entrypoint.sh directly to the typed gateway-boot entrypoint", () => {
    expect(entrypoint.trim().split("\n")).toEqual([
      "#!/bin/sh",
      'exec /octogee/gateway/bundled-entrypoint-runner.sh /octogee/scripts/entrypoints/gateway-boot.ts "$@"',
    ]);
  });

  it("finds the entry scripts (sanity — regex still matches)", () => {
    expect(entrypointScripts().length).toBeGreaterThan(0);
    expect(entrypointScripts()).toContain("scripts/entrypoints/gateway-boot.ts");
  });

  it("every script the entrypoint runs is installed as a shim in /octogee/scripts and registered in octogee-supervisor", () => {
    const uncoveredShims = entrypointScripts().filter((p) => !dockerShims.has(p));
    const missingSubcommands = entrypointScripts()
      .map((p) => p.replace(/^scripts\/entrypoints\//, "").replace(/^scripts\//, "").replace(/\.(?:ts|mjs|js)$/, ""))
      .filter((stem) => !goSubcommands.has(stem));

    expect(uncoveredShims, `gateway boot runs these shims but gateway/Dockerfile never installs them: ${uncoveredShims.join(", ")}`).toEqual([]);
    expect(missingSubcommands, `gateway boot runs these subcommands missing from main.go: ${missingSubcommands.join(", ")}`).toEqual([]);
  });

  it("standard-image gateway scripts the entrypoint runs exist and are COPYed into the standard gateway image", () => {
    const scripts = entrypointInfraGatewayScripts();
    const copied = dockerInfraGatewayFiles();
    const missing = scripts.filter((p) => !existsSync(path.join(platformRoot, p)));
    const isolatedBaseScripts = new Set([
      "gateway/stamp-claude-first-run.mjs",
    ]);
    const uncopied = scripts.filter((p) => !isolatedBaseScripts.has(p) && !copied.has(p));

    expect(missing, `gateway boot references nonexistent gateway files: ${missing.join(", ")}`).toEqual([]);
    expect(
      uncopied,
      `gateway boot runs these but gateway/Dockerfile never COPYs them: ${uncopied.join(", ")}`,
    ).toEqual([]);
  });

  it("installs the octogee config status and adoption helper in every isolated gateway image", () => {
    expect(existsSync(path.join(platformRoot, "gateway/octogee"))).toBe(true);
    expect(dockerfile).toMatch(/COPY gateway\/octogee \/usr\/local\/bin\/octogee/);
    expect(dockerfile).toMatch(/chmod 755[^\n]*\/usr\/local\/bin\/octogee/);
  });

  it("ships no image capability markers — probes are identity-pure (GATEWAY-SIMPLE-ROLL-SPEC)", () => {
    expect(dockerfile).not.toContain("/opt/octogee/capabilities/");
  });

  it("does not reinstate the unconditional openclaw file-log mirror", () => {
    expect(bootSources).not.toContain("tail -F /tmp/openclaw-1000");
    expect(bootSources).not.toContain("[openclaw-file]");
  });
});

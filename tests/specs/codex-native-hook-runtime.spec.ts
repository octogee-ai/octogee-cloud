import { spawnSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const verifier = path.resolve(import.meta.dirname, "../../gateway/verify-codex-native-hook-runtime.mjs");
const roots: string[] = [];
afterEach(() => {
  for (const root of roots.splice(0)) rmSync(root, { recursive: true, force: true });
});

function verify(symbol: string | null) {
  const root = mkdtempSync(path.join(tmpdir(), "codex-native-hook-"));
  roots.push(root);
  mkdirSync(path.join(root, "dist"));
  mkdirSync(path.join(root, "node_modules/openclaw"), { recursive: true });
  writeFileSync(path.join(root, "package.json"), JSON.stringify({ name: "@openclaw/codex", type: "module" }));
  writeFileSync(path.join(root, "node_modules/openclaw/package.json"), JSON.stringify({
    name: "openclaw", type: "module", exports: { "./plugin-sdk/native-hook-relay-runtime": "./relay.js" },
  }));
  writeFileSync(path.join(root, "node_modules/openclaw/relay.js"), "export function registerNativeHookRelayForBundledRuntime() {}\n");
  writeFileSync(path.join(root, "dist/index.js"), "export default {};\n");
  if (symbol) writeFileSync(path.join(root, "dist/run-attempt.js"),
    `import { ${symbol} } from 'openclaw/plugin-sdk/native-hook-relay-runtime';\nexport { ${symbol} };\n`);
  return spawnSync(process.execPath, [verifier, path.join(root, "package.json")], { encoding: "utf8" });
}

describe("Codex lazy native-hook runtime linkage", () => {
  it("rejects the retired SDK export even when the plugin entry imports successfully", () => {
    const result = verify("registerRetainedNativeHookRelayForBundledRuntime");
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("does not provide an export named 'registerRetainedNativeHookRelayForBundledRuntime'");
  });

  it("imports the source-matched native-hook consumer", () => {
    const result = verify("registerNativeHookRelayForBundledRuntime");
    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain("PASS (1 modules)");
  });

  it("fails when no native-hook consumer was packaged", () => {
    const result = verify(null);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("consumer is absent");
  });
});

describe("Bun AOT Codex qualification", () => {
  const aotVerifier = path.resolve(import.meta.dirname, "../../gateway/openclaw-tarball/qualify/verify-codex-aot.mjs");
  const entry = (source: string) => ({ source, entry: `/$bunfs/root/runtime/${source}` });
  const relay = "openclaw/plugin-sdk/native-hook-relay-runtime";
  const codex = { id: "codex", origin: "bundled", status: "loaded", imported: true };
  function inspect(plugin = codex, withRelay = true) {
    const root = mkdtempSync(path.join(tmpdir(), "codex-aot-"));
    roots.push(root);
    const manifest = path.join(root, "manifest.json");
    writeFileSync(manifest, JSON.stringify({
      mode: "aot",
      plugins: { contract: {
        plugins: { codex: { runtime: [entry("dist/extensions/codex/index.js")] } },
        sdk: withRelay ? { [relay]: entry("dist/plugin-sdk/native-hook-relay-runtime.js") } : {},
      } },
    }));
    return spawnSync(process.execPath, [aotVerifier, manifest], {
      encoding: "utf8", input: JSON.stringify({ inspectionScope: "cli", plugin }),
    });
  }
  it("verifies an embedded Codex runtime without a loose dist tree", () => {
    const result = inspect();
    expect(result.status, result.stderr).toBe(0);
  });
  it("rejects missing relay linkage even when Codex loads", () => {
    expect(inspect(codex, false).stderr).toContain("Missing embedded native-hook relay");
  });
  it.each([{ imported: false }, { origin: "global" }, { status: "error" }])(
    "rejects an unverified runtime %j", (change) => {
      expect(inspect({ ...codex, ...change }).stderr).toContain("Expected loaded bundled Codex");
    },
  );
});

import { execFileSync, spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import { chmodSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { afterEach, describe, expect, it } from "vitest";
import { parse as parseYaml } from "yaml";

const cloudRoot = fileURLToPath(new URL("../..", import.meta.url));
const aotDir = join(cloudRoot, "gateway/openclaw-tarball/aot");
const applyScript = join(aotDir, "apply-carry-patches.mjs");
const verifyScript = join(aotDir, "verify-aot-archive.mjs");
const defaultPatchesDir = join(aotDir, "patches");
const defaultPluginsFile = join(aotDir, "plugins.txt");
const DEFAULT_ARCHIVE_NAME = "openclaw-aot-linux-x64.tar.gz";
const PINNED_BUN_SHA256 = "323303f7f3d43ff465f76d452a6a3a4a95c1493f76a4441b3f819f9a4e197f63";

const scratch: string[] = [];

function createTempDir(prefix: string) {
  const dir = mkdtempSync(join(tmpdir(), prefix));
  scratch.push(dir);
  return dir;
}

afterEach(() => {
  for (const dir of scratch.splice(0)) rmSync(dir, { recursive: true, force: true });
});

function runApplyCli(args: string[]) {
  return spawnSync(process.execPath, [applyScript, ...args], { encoding: "utf8" });
}

function runVerifyCli(args: string[]) {
  return spawnSync(process.execPath, [verifyScript, ...args], { encoding: "utf8" });
}

function initGitRepo(files: Record<string, string>) {
  const repo = createTempDir("aot-carry-repo-");
  execFileSync("git", ["-C", repo, "init", "-q"]);
  execFileSync("git", ["-C", repo, "config", "user.email", "test@example.com"]);
  execFileSync("git", ["-C", repo, "config", "user.name", "Test"]);
  for (const [rel, content] of Object.entries(files)) {
    const full = join(repo, rel);
    mkdirSync(join(full, ".."), { recursive: true });
    writeFileSync(full, content);
  }
  execFileSync("git", ["-C", repo, "add", "-A"]);
  execFileSync("git", ["-C", repo, "commit", "-q", "-m", "init"]);
  return repo;
}

function makePatchFromChange(baseFiles: Record<string, string>, updatedFiles: Record<string, string>) {
  const repo = initGitRepo(baseFiles);
  for (const [rel, content] of Object.entries(updatedFiles)) {
    const full = join(repo, rel);
    mkdirSync(join(full, ".."), { recursive: true });
    writeFileSync(full, content);
  }
  execFileSync("git", ["-C", repo, "add", "-A"]);
  return execFileSync("git", ["-C", repo, "diff", "--cached"], { encoding: "utf8" });
}

function sha256(content: string | Buffer) {
  return createHash("sha256").update(content).digest("hex");
}

function buildSyntheticAotFixture({
  sourceSha = "a".repeat(40),
  plugins = ["codex", "mattermost", "openshell", "parallel"],
  executableMode = 0o755,
  mode = "aot",
  supportBuildIdOverride,
  tamperArchive = false,
  carryPatches = { "0001-first.patch": "4".repeat(64) },
}: {
  sourceSha?: string;
  plugins?: string[];
  executableMode?: number;
  mode?: string;
  supportBuildIdOverride?: string;
  tamperArchive?: boolean;
  carryPatches?: Record<string, string> | null;
} = {}) {
  const dir = createTempDir("aot-verify-fixture-");
  const stage = join(dir, "stage");
  const out = join(dir, "out");
  mkdirSync(join(stage, "runtime/dist"), { recursive: true });
  mkdirSync(out, { recursive: true });

  const openclawBytes = Buffer.from("#!/bin/sh\necho 2026.12.20\n");
  const runtimeFile = Buffer.from("export const ok = true;\n");
  writeFileSync(join(stage, "openclaw"), openclawBytes);
  chmodSync(join(stage, "openclaw"), executableMode);
  writeFileSync(join(stage, "runtime/dist/entry.js"), runtimeFile);

  const runtimeFileSha = sha256(runtimeFile);
  const runtimeTreeSha = sha256(`dist/entry.js\0file\0${runtimeFileSha}\n`);
  const buildId = "1".repeat(64);
  const pluginSetSha256 = "2".repeat(64);
  const moduleGraphSha256 = "3".repeat(64);

  const manifest = {
    mode,
    target: { platform: "linux", arch: "x64" },
    openclaw: { commit: sourceSha, version: "2026.12.20" },
    ...(carryPatches ? { carryPatches } : {}),
    bun: { revision: "1.5.0+9749a871a", executableSha256: PINNED_BUN_SHA256 },
    build: { id: buildId, pluginSetSha256, moduleGraphSha256 },
    plugins: { embedded: plugins, omitted: [] },
    executable: { sizeBytes: openclawBytes.length, sha256: sha256(openclawBytes) },
    runtime: {
      symlinkCount: 0,
      sizeBytes: runtimeFile.length,
      fileCount: 1,
      sha256: runtimeTreeSha,
    },
  };
  const supportManifest = {
    build: {
      id: supportBuildIdOverride ?? buildId,
      pluginSetSha256,
      moduleGraphSha256,
    },
  };

  const manifestText = `${JSON.stringify(manifest, null, 2)}\n`;
  const supportText = `${JSON.stringify(supportManifest, null, 2)}\n`;
  writeFileSync(join(stage, "manifest.json"), manifestText);
  writeFileSync(join(out, "manifest.json"), manifestText);
  writeFileSync(join(out, "support-manifest.json"), supportText);

  const runtimeChecksums = [
    `${sha256(manifestText)}  manifest.json`,
    `${sha256(openclawBytes)}  openclaw`,
    `${runtimeFileSha}  runtime/dist/entry.js`,
  ].join("\n") + "\n";
  writeFileSync(join(out, "runtime-checksums.sha256"), runtimeChecksums);

  if (tamperArchive) {
    writeFileSync(join(stage, "runtime/dist/entry.js"), "export const ok = false;\n");
  }

  const archivePath = join(out, DEFAULT_ARCHIVE_NAME);
  execFileSync("tar", ["-czf", archivePath, "-C", stage, "openclaw", "runtime", "manifest.json"], {
    env: { ...process.env, COPYFILE_DISABLE: "1" },
  });

  const pluginsFile = join(dir, "plugins.txt");
  writeFileSync(pluginsFile, `${plugins.join("\n")}\n`);

  const sums = [DEFAULT_ARCHIVE_NAME, "runtime-checksums.sha256", "manifest.json", "support-manifest.json"]
    .map(name => `${sha256(readFileSync(join(out, name)))}  ${name}`)
    .join("\n") + "\n";
  writeFileSync(join(out, "SHA256SUMS"), sums);

  return { out, pluginsFile, sourceSha, archiveSha256: sha256(readFileSync(archivePath)) };
}

describe("OpenClaw AOT carry patches and verifier CLI", () => {
  it("ships the ordered production carry patches and the 88-plugin closure", () => {
    const patches = readdirSync(defaultPatchesDir).filter(name => name.endsWith(".patch")).sort();
    expect(patches).toEqual([
      "0001-bound-launcher-inspection.patch",
      "0002-bun-standalone-support-staging.patch",
      "0003-bun-plugin-scanner-lazy-imports.patch",
      "0004-node-host-launcher-standalone-entry.patch",
      "0005-retry-cold-storage-discovery.patch",
      "0006-bun-worker-checkpoint-clock.patch",
      "0007-release-transcript-planner-admission-turn.patch",
      "0008-log-schema-admission-invalidation.patch",
      "0009-retry-transcript-projection-recovery.patch",
      "0010-confirm-mattermost-socket-after-wake.patch",
    ]);
    const patch4 = readFileSync(join(defaultPatchesDir, "0004-node-host-launcher-standalone-entry.patch"), "utf8");
    expect(patch4).toContain("import { isStandaloneRuntimeExecutable, resolveOpenClawCliInvocation } from \"./cli-invocation.mjs\";");
    expect(patch4).toContain("entryPath: !selected.runtimeRoot && isStandaloneRuntimeExecutable() ? null : selected.entryPath,");
    const plugins = readFileSync(defaultPluginsFile, "utf8")
      .split(/\r?\n/)
      .map(line => line.trim())
      .filter(line => line.length > 0 && !line.startsWith("#"));
    expect(plugins).toHaveLength(88);
    expect(plugins).toEqual(expect.arrayContaining(["mattermost", "parallel", "codex", "openshell"]));
  });

  it("applies 0004-node-host-launcher-standalone-entry.patch cleanly and passes entryPath: null for standalone executables", () => {
    const base = [
      ...Array.from({ length: 17 }, (_, i) => `// line ${i + 1}`),
      "import { Socket } from \"node:net\";",
      "import path from \"node:path\";",
      "import { pathToFileURL } from \"node:url\";",
      "import { resolveOpenClawCliInvocation } from \"./cli-invocation.mjs\";",
      "",
      "const CHILD_ARGUMENT = \"--openclaw-node-host-child\";",
      "const MANAGED_CHILD_ARGUMENT = \"--openclaw-node-host-managed-child\";",
      "export async function runPatched(selected, childExecArgv = [], childArguments = [], restartArgs = []) {",
      ...Array.from({ length: 556 }, (_, i) => `// line ${i + 26}`),
      "      let readyKillTimer;",
      "      const result = await new Promise((resolve, reject) => {",
      "        const childInvocation = resolveOpenClawCliInvocation({",
      "          entryPath: selected.entryPath,",
      "          execArgv: childExecArgv,",
      "          args: [...childArguments, ...restartArgs],",
      "        });",
      "        resolve(childInvocation);",
      "      });",
      "      return result;",
      "}",
      "",
    ].join("\n");
    const cliStub = [
      "export function isStandaloneRuntimeExecutable() {",
      "  return process.env.STUB_STANDALONE === \"1\";",
      "}",
      "export function resolveOpenClawCliInvocation(args) {",
      "  return args;",
      "}",
      "",
    ].join("\n");
    const scratchCheckout = initGitRepo({
      "node-host-launcher.mjs": base,
      "cli-invocation.mjs": cliStub,
    });
    const patch4 = readFileSync(join(defaultPatchesDir, "0004-node-host-launcher-standalone-entry.patch"), "utf8");
    execFileSync("git", ["-C", scratchCheckout, "apply", "--check"], { input: patch4 });
    execFileSync("git", ["-C", scratchCheckout, "apply"], { input: patch4 });

    const runCase = (standalone: boolean, selected: { runtimeRoot: string | null; entryPath: string }) => {
      const res = spawnSync(
        process.execPath,
        [
          "--input-type=module",
          "-e",
          `import { runPatched } from ${JSON.stringify(`file://${join(scratchCheckout, "tmp", "..", "node-host-launcher.mjs")}`)}; console.log(JSON.stringify(await runPatched(${JSON.stringify(selected)})));`,
        ],
        {
          encoding: "utf8",
          env: { ...process.env, STUB_STANDALONE: standalone ? "1" : "0" },
        },
      );
      expect(res.status, res.stderr).toBe(0);
      return JSON.parse(res.stdout) as { entryPath: string | null };
    };

    expect(runCase(true, { runtimeRoot: null, entryPath: "/$bunfs/root/openclaw" }).entryPath).toBeNull();
    expect(runCase(true, { runtimeRoot: "/opt/openclaw", entryPath: "/opt/openclaw/openclaw.mjs" }).entryPath).toBe("/opt/openclaw/openclaw.mjs");
    expect(runCase(false, { runtimeRoot: null, entryPath: "/app/openclaw.mjs" }).entryPath).toBe("/app/openclaw.mjs");
  });

  it("applies patches cleanly, skips already-applied patches idempotently, and supports --dry-run", () => {
    const patchDir = createTempDir("aot-patches-");
    const patch1 = makePatchFromChange(
      { "src/a.ts": "export const a = 1;\n" },
      { "src/a.ts": "export const a = 2;\n" },
    );
    const patch2 = makePatchFromChange(
      { "src/b.ts": "export const b = 1;\n" },
      { "src/b.ts": "export const b = 2;\n", "src/new.ts": "export const added = true;\n" },
    );
    writeFileSync(join(patchDir, "0001-first.patch"), patch1);
    writeFileSync(join(patchDir, "0002-second.patch"), patch2);

    const scratchCheckout = initGitRepo({ "src/a.ts": "export const a = 1;\n", "src/b.ts": "export const b = 1;\n" });

    const dry = runApplyCli([`--checkout=${scratchCheckout}`, `--patches-dir=${patchDir}`, "--dry-run", "--json"]);
    expect(dry.status, dry.stderr).toBe(0);
    expect(JSON.parse(dry.stdout).results).toEqual([
      { patch: "0001-first.patch", status: "would-apply" },
      { patch: "0002-second.patch", status: "would-apply" },
    ]);
    expect(readFileSync(join(scratchCheckout, "tmp", "..", "src/a.ts"), "utf8")).toBe("export const a = 1;\n");

    const record = join(createTempDir("aot-record-"), "carry-patches.json");
    const expectedRecord = { "0001-first.patch": sha256(patch1), "0002-second.patch": sha256(patch2) };
    const applied = runApplyCli([`--checkout=${scratchCheckout}`, `--patches-dir=${patchDir}`, `--record=${record}`, "--json"]);
    expect(applied.status, applied.stderr).toBe(0);
    expect(JSON.parse(readFileSync(record, "utf8"))).toEqual(expectedRecord);
    expect(JSON.parse(applied.stdout).results).toEqual([
      { patch: "0001-first.patch", status: "applied" },
      { patch: "0002-second.patch", status: "applied" },
    ]);
    expect(readFileSync(join(scratchCheckout, "tmp", "..", "src/a.ts"), "utf8")).toBe("export const a = 2;\n");
    expect(readFileSync(join(scratchCheckout, "tmp", "..", "src/new.ts"), "utf8")).toBe("export const added = true;\n");

    rmSync(record);
    const secondPass = runApplyCli([`--checkout=${scratchCheckout}`, `--patches-dir=${patchDir}`, `--record=${record}`, "--json"]);
    expect(secondPass.status, secondPass.stderr).toBe(0);
    expect(JSON.parse(readFileSync(record, "utf8"))).toEqual(expectedRecord);
    expect(JSON.parse(secondPass.stdout).results).toEqual([
      { patch: "0001-first.patch", status: "already-applied" },
      { patch: "0002-second.patch", status: "already-applied" },
    ]);
  });

  it("exits non-zero naming the conflicting patch when neither forward nor reverse check passes", () => {
    const patchDir = createTempDir("aot-conflict-patches-");
    const patch = makePatchFromChange(
      { "src/a.ts": "export const a = 1;\n" },
      { "src/a.ts": "export const a = 2;\n" },
    );
    writeFileSync(join(patchDir, "0001-conflict.patch"), patch);

    const checkout = initGitRepo({ "src/a.ts": "export const a = 999;\n" });
    const failed = runApplyCli([`--checkout=${checkout}`, `--patches-dir=${patchDir}`]);
    expect(failed.status).toBe(1);
    expect(failed.stderr).toContain("0001-conflict.patch");
  });

  it("verifies a deterministic AOT archive with streaming tar checks and rejects tampering", () => {
    const valid = buildSyntheticAotFixture();
    const ok = runVerifyCli([
      `--dir=${valid.out}`,
      `--expected-sha256=${valid.archiveSha256}`,
      `--source-sha=${valid.sourceSha}`,
      `--bun-sha256=${PINNED_BUN_SHA256}`,
      `--plugins-file=${valid.pluginsFile}`,
      "--json",
    ]);
    expect(ok.status, ok.stderr).toBe(0);
    expect(JSON.parse(ok.stdout)).toMatchObject({
      archive: DEFAULT_ARCHIVE_NAME,
      archiveSha256: valid.archiveSha256,
      runtimeFileCount: 1,
      embeddedPlugins: 4,
    });

    const wrongMode = buildSyntheticAotFixture({ mode: "jit" });
    const wrongModeRes = runVerifyCli([`--dir=${wrongMode.out}`, `--plugins-file=${wrongMode.pluginsFile}`]);
    expect(wrongModeRes.status).toBe(1);
    expect(wrongModeRes.stderr).toContain('manifest.mode must be "aot"');

    for (const carryPatches of [null, { "0001-first.patch": "applied" }]) {
      const unrecorded = buildSyntheticAotFixture({ carryPatches });
      const unrecordedRes = runVerifyCli([`--dir=${unrecorded.out}`, `--plugins-file=${unrecorded.pluginsFile}`]);
      expect(unrecordedRes.status).toBe(1);
      expect(unrecordedRes.stderr).toContain("manifest.carryPatches");
    }

    const badSupport = buildSyntheticAotFixture({ supportBuildIdOverride: "9".repeat(64) });
    const badSupportRes = runVerifyCli([`--dir=${badSupport.out}`, `--plugins-file=${badSupport.pluginsFile}`]);
    expect(badSupportRes.status).toBe(1);
    expect(badSupportRes.stderr).toContain("support-manifest.json mismatch for build.id");

    const badPlugins = buildSyntheticAotFixture({ plugins: ["codex", "mattermost"] });
    writeFileSync(badPlugins.pluginsFile, "codex\nmattermost\nparallel\n");
    const badPluginsRes = runVerifyCli([`--dir=${badPlugins.out}`, `--plugins-file=${badPlugins.pluginsFile}`]);
    expect(badPluginsRes.status).toBe(1);
    expect(badPluginsRes.stderr).toContain("plugins.txt closure mismatch");

    const tampered = buildSyntheticAotFixture({ tamperArchive: true });
    const tamperedRes = runVerifyCli([`--dir=${tampered.out}`, `--plugins-file=${tampered.pluginsFile}`]);
    expect(tamperedRes.status).toBe(1);
    expect(tamperedRes.stderr).toContain("archive inventory mismatch");

    const nonExec = buildSyntheticAotFixture({ executableMode: 0o644 });
    const nonExecRes = runVerifyCli([`--dir=${nonExec.out}`, `--plugins-file=${nonExec.pluginsFile}`]);
    expect(nonExecRes.status).toBe(1);
    expect(nonExecRes.stderr).toContain("openclaw binary is not executable");
  });

  it("enforces zizmor and pinning invariants on .github/workflows/build-openclaw-aot.yml", () => {
    const raw = readFileSync(join(cloudRoot, ".github/workflows/build-openclaw-aot.yml"), "utf8");
    const workflow = parseYaml(raw) as {
      permissions?: Record<string, string>;
      on?: { workflow_dispatch?: { inputs?: Record<string, unknown> } };
      jobs?: Record<string, {
        "runs-on"?: string;
        "timeout-minutes"?: number;
        permissions?: Record<string, string>;
        steps?: Array<{ uses?: string; with?: Record<string, unknown>; env?: Record<string, string>; run?: string }>;
      }>;
    };

    expect(workflow.permissions).toEqual({ contents: "read" });
    expect(Object.keys(workflow.on?.workflow_dispatch?.inputs ?? {}).sort()).toEqual([
      "apply_carry_patches",
      "openclaw_repository",
      "source_sha",
    ]);

    const job = workflow.jobs?.["build-aot"];
    expect(job?.["runs-on"]).toBe("ubuntu-24.04");
    expect(job?.["timeout-minutes"]).toBe(210);
    expect(job?.permissions).toEqual({ contents: "read" });

    const steps = job?.steps ?? [];
    for (const step of steps) {
      if (step.uses) {
        expect(step.uses, `action must be pinned to 40-char SHA: ${step.uses}`).toMatch(/^[^@]+@[a-f0-9]{40}$/);
      }
      if (step.uses?.startsWith("actions/checkout@")) {
        expect(step.with?.["persist-credentials"]).toBe(false);
      }
      if (step.run) {
        expect(step.run, "run block must not interpolate GitHub expressions").not.toContain("${{");
      }
    }

    const usesList = steps.map(step => step.uses).filter(Boolean);
    expect(usesList).toEqual([
      "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1",
      "actions/setup-node@8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce",
      "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9",
    ]);
    expect(raw).toContain("fallocate -l 16G /swapfile-aot");
    expect(raw).toContain("node-version: 24.24.0");
  });
});

import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const gate = resolve(import.meta.dirname, "../../gateway/verify-runtime-image.sh");
const roots: string[] = [];

type ImageShape = {
  runtimeMode?: "node" | "bun-aot";
  aotManifestMode?: string;
  aotBinary?: boolean;
  coexistNodeOpenClaw?: boolean;
  bundledMattermost?: boolean;
  bundledCodex?: boolean;
  bundledParallel?: boolean;
  bundledOpenshell?: boolean;
  stagedPlugins?: string[];
  globalPackages?: string[];
  tools?: string[];
  chromium?: boolean;
  ghLeaksSessionBus?: boolean;
};

function sha256(content: string): string {
  return createHash("sha256").update(content).digest("hex");
}

function executable(path: string) {
  writeFileSync(path, "#!/usr/bin/env bash\n");
  chmodSync(path, 0o755);
}

function fakeImage({
  runtimeMode = "node",
  aotManifestMode = "aot",
  aotBinary = true,
  coexistNodeOpenClaw = false,
  bundledMattermost = true,
  bundledCodex = true,
  bundledParallel = true,
  bundledOpenshell = true,
  stagedPlugins = [],
  globalPackages = [],
  tools = ["openshell"],
  chromium = false,
  ghLeaksSessionBus = false,
}: ImageShape = {}) {
  const root = mkdtempSync(join(tmpdir(), "gateway-runtime-image-"));
  roots.push(root);
  const globalRoot = join(root, "global");
  const aotRoot = join(root, "openclaw-aot");
  const runtimeRoot = join(root, "runtime-deps");
  const toolBin = join(root, "bin");
  mkdirSync(globalRoot, { recursive: true });
  mkdirSync(runtimeRoot, { recursive: true });
  mkdirSync(toolBin, { recursive: true });

  const bundledRoot =
    runtimeMode === "bun-aot"
      ? join(aotRoot, "runtime", "dist", "extensions")
      : join(globalRoot, "openclaw", "dist", "extensions");
  mkdirSync(bundledRoot, { recursive: true });

  if (runtimeMode === "bun-aot") {
    if (aotBinary) executable(join(aotRoot, "openclaw"));
    writeFileSync(join(aotRoot, "manifest.json"), JSON.stringify({ mode: aotManifestMode, openclaw: { commit: "a".repeat(40) } }));
    if (coexistNodeOpenClaw) {
      mkdirSync(join(globalRoot, "openclaw"), { recursive: true });
    }
  }

  if (bundledMattermost) {
    const bundled = join(bundledRoot, "mattermost");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/mattermost" }));
  }
  if (bundledCodex) {
    const bundled = join(bundledRoot, "codex");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/codex" }));
  }
  if (bundledParallel) {
    const bundled = join(bundledRoot, "parallel");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/parallel-plugin" }));
  }
  if (bundledOpenshell) {
    const bundled = join(bundledRoot, "openshell");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/openshell-sandbox" }));
  }
  for (const plugin of stagedPlugins) {
    mkdirSync(join(runtimeRoot, "projects", plugin, "node_modules", "@openclaw", plugin), { recursive: true });
  }
  for (const packageName of globalPackages) {
    mkdirSync(join(globalRoot, packageName), { recursive: true });
  }
  for (const tool of tools) executable(join(toolBin, tool));
  const chromiumBin = join(root, "chromium");
  if (chromium) executable(chromiumBin);
  const sessionBus = join(root, "dbus-daemon");
  writeFileSync(sessionBus, '#!/bin/sh\nsleep "$1"\n:\n');
  chmodSync(sessionBus, 0o755);
  const ghBin = join(root, "gh");
  writeFileSync(ghBin, [
    "#!/usr/bin/env bash",
    ghLeaksSessionBus ? `"${sessionBus}" 30 </dev/null >/dev/null 2>&1 &` : "",
    'echo "no oauth token found for github.com" >&2',
    "exit 1",
    "",
  ].join("\n"));
  chmodSync(ghBin, 0o755);

  const lockPath = join(root, "package-lock.json");
  const groupsPath = join(root, "groups.json");
  writeFileSync(lockPath, '{"lockfileVersion":3}\n');
  writeFileSync(groupsPath, '{"groups":[]}\n');

  return {
    env: {
      OPENCLAW_RUNTIME_DEPS_ROOT: runtimeRoot,
      NPM_GLOBAL_ROOT: globalRoot,
      OPENCLAW_AOT_ROOT: aotRoot,
      OCTOGEE_TOOL_BIN_DIR: toolBin,
      OCTOGEE_CHROMIUM_BIN: chromiumBin,
      OCTOGEE_GH_BIN: ghBin,
    },
    toolchainEnv: {
      OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256: sha256('{"lockfileVersion":3}\n'),
      OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH: lockPath,
      OCTOGEE_BUILDER_TOOL_GROUPS_SHA256: sha256('{"groups":[]}\n'),
      OCTOGEE_BUILDER_TOOL_GROUPS_PATH: groupsPath,
    },
    globalRoot,
  };
}

function fakeIsolatedImage(overrides: ImageShape = {}) {
  return fakeImage({
    globalPackages: ["@anthropic-ai/claude-code", "@openai/codex"],
    tools: ["claude", "codex", "openshell"],
    chromium: true,
    ...overrides,
  });
}

function verify(profile: string, env: Record<string, string>) {
  const { PATH, HOME } = process.env;
  return spawnSync("bash", [gate, profile], {
    encoding: "utf8",
    env: { PATH: PATH ?? "", HOME: HOME ?? "", ...env },
  });
}

afterEach(() => {
  for (const root of roots.splice(0)) {
    spawnSync("pkill", ["-f", join(root, "dbus-daemon")]);
    rmSync(root, { recursive: true, force: true });
  }
});

describe("gateway runtime image gate", () => {
  it.each(["node", "bun-aot"] as const)("passes a lean Shared gateway image in %s mode with bundled plugins and openshell", (runtimeMode) => {
    const image = fakeImage({ runtimeMode });

    const result = verify("gateway", image.env);

    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain("OpenClaw runtime image gate: PASS (gateway)");
  });

  it("rejects an unknown profile", () => {
    const result = verify("operator", fakeImage().env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("unknown image profile: operator");
  });

  it("rejects Mattermost staged as a runtime dependency instead of bundled", () => {
    const image = fakeImage({ stagedPlugins: ["mattermost", "parallel-plugin", "codex"] });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("@openclaw/mattermost must not be staged");
  });

  it("rejects a missing bundled Mattermost extension", () => {
    const result = verify("gateway", fakeImage({ bundledMattermost: false }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Mattermost is not bundled");
  });

  it("rejects Parallel files staged without a discoverable bundled package", () => {
    const image = fakeImage({ bundledParallel: false, stagedPlugins: ["parallel-plugin"] });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Parallel is not bundled");
  });

  it("rejects a missing bundled Codex companion", () => {
    const result = verify("gateway", fakeImage({ bundledCodex: false }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Codex is not bundled");
  });

  it("rejects a missing bundled OpenShell extension", () => {
    const result = verify("gateway", fakeImage({ bundledOpenshell: false }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("OpenShell is not bundled");
  });

  it("rejects managed Codex that could shadow the image-owned companion", () => {
    const result = verify("gateway", fakeImage({ stagedPlugins: ["parallel-plugin", "codex"] }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("@openclaw/codex must not be staged");
  });

  it("rejects a Bun AOT image with invalid manifest mode, missing binary, or coexisting Node openclaw root", () => {
    const badManifest = verify("gateway", fakeImage({ runtimeMode: "bun-aot", aotManifestMode: "node" }).env);
    expect(badManifest.status).not.toBe(0);
    expect(badManifest.stderr).toContain("manifest.json does not declare mode=aot");

    const missingBinary = verify("gateway", fakeImage({ runtimeMode: "bun-aot", aotBinary: false }).env);
    expect(missingBinary.status).not.toBe(0);
    expect(missingBinary.stderr).toContain("OpenClaw AOT binary is not executable");

    const coexisting = verify("gateway", fakeImage({ runtimeMode: "bun-aot", coexistNodeOpenClaw: true }).env);
    expect(coexisting.status).not.toBe(0);
    expect(coexisting.stderr).toContain("Node OpenClaw root must not coexist with Bun AOT runtime");
  });

  it.each(["claude", "codex"])("rejects Shared gateway image leaking Builder CLI %s", (leakedTool) => {
    const image = fakeImage({ tools: ["openshell", leakedTool] });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`Shared gateway image must not ship`);
    expect(result.stderr).toContain(`/${leakedTool}`);
  });

  it("rejects Shared gateway image leaking executable chromium", () => {
    const image = fakeImage({ chromium: true });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Shared gateway image must not ship executable");
  });

  it("rejects a missing openshell launcher on gateway", () => {
    const image = fakeImage({ tools: [] });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("/openshell is not executable");
  });

  it.each(["gateway", "isolated"])("rejects a %s image whose openshell --version fails", (profile) => {
    const image = profile === "isolated" ? fakeIsolatedImage() : fakeImage();
    writeFileSync(join(image.env.OCTOGEE_TOOL_BIN_DIR, "openshell"), "#!/usr/bin/env bash\nexit 1\n");

    const result = verify(profile, { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("openshell --version failed");
  });

  it("rejects a globally installed @sparticuz/chromium payload", () => {
    const image = fakeImage();
    mkdirSync(join(image.globalRoot, "@sparticuz", "chromium"), { recursive: true });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("@sparticuz/chromium must not be installed");
  });
});

describe("isolated runtime image gate", () => {
  it.each(["node", "bun-aot"] as const)("passes when the Builder image and toolchain catalog match in %s mode", (runtimeMode) => {
    const image = fakeIsolatedImage({ runtimeMode });

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain("OpenClaw runtime image gate: PASS (isolated)");
  });

  it("does not require the toolchain catalog for the gateway profile", () => {
    const image = fakeImage();

    const result = verify("gateway", image.env);

    expect(result.status, result.stderr).toBe(0);
  });

  it.each(["@anthropic-ai/claude-code", "@openai/codex"])("rejects an isolated image missing global %s", (missing) => {
    const image = fakeIsolatedImage({
      globalPackages: ["@anthropic-ai/claude-code", "@openai/codex"].filter((name) => name !== missing),
    });

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`${missing} is absent`);
  });

  it.each(["claude", "codex", "openshell"])("rejects an isolated image with a non-executable %s launcher", (tool) => {
    const image = fakeIsolatedImage({ tools: ["claude", "codex", "openshell"].filter((name) => name !== tool) });

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`/${tool} is not executable`);
  });

  it.each(["claude", "codex"])("rejects an isolated image whose executable %s launcher fails --version", (tool) => {
    const image = fakeIsolatedImage();
    writeFileSync(
      join(image.env.OCTOGEE_TOOL_BIN_DIR, tool),
      `#!/usr/bin/env bash\necho "Error: ${tool} native binary not installed." >&2\nexit 1\n`,
    );

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`${tool} --version failed`);
  });

  it("rejects an isolated image whose gh auth token leaves a session bus daemon behind", () => {
    const image = fakeIsolatedImage({ ghLeaksSessionBus: true });

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("gh auth token leaves dbus-daemon processes behind");
  });

  it("checks the gh that PATH resolves on isolated when no gh is named", () => {
    const image = fakeIsolatedImage({ ghLeaksSessionBus: true });
    const { OCTOGEE_GH_BIN: ghBin, ...env } = image.env;

    const result = verify("isolated", { ...env, ...image.toolchainEnv, PATH: `${dirname(ghBin)}:${process.env.PATH ?? ""}` });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("gh auth token leaves dbus-daemon processes behind");
  });

  it("rejects an isolated image without pgrep instead of counting no daemons", () => {
    const image = fakeIsolatedImage();
    const bin = join(dirname(image.env.OCTOGEE_GH_BIN), "path-without-pgrep");
    mkdirSync(bin);
    for (const tool of ["bash", "env", "find", "mktemp", "rm", "tr", "wc"]) {
      symlinkSync(spawnSync("bash", ["-c", `command -v ${tool}`], { encoding: "utf8" }).stdout.trim(), join(bin, tool));
    }

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv, PATH: bin });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("pgrep is required");
  });

  it("rejects an isolated image missing system chromium", () => {
    const image = fakeIsolatedImage({ chromium: false });

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("chromium is not executable");
  });

  it.each([
    "OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256",
    "OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH",
    "OCTOGEE_BUILDER_TOOL_GROUPS_SHA256",
    "OCTOGEE_BUILDER_TOOL_GROUPS_PATH",
  ])("rejects a isolated image missing %s", (missing) => {
    const image = fakeIsolatedImage();
    const toolchainEnv = Object.fromEntries(
      Object.entries(image.toolchainEnv).filter(([name]) => name !== missing),
    );

    const result = verify("isolated", { ...image.env, ...toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`${missing} is unset in the isolated image`);
  });

  it("rejects a toolchain lock that drifted from its recorded digest", () => {
    const image = fakeIsolatedImage();
    writeFileSync(image.toolchainEnv.OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH, "{}\n");

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Isolated toolchain lock does not match");
  });

  it("rejects a tool group catalog that drifted from its recorded digest", () => {
    const image = fakeIsolatedImage();
    writeFileSync(image.toolchainEnv.OCTOGEE_BUILDER_TOOL_GROUPS_PATH, "{}\n");

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Isolated tool groups do not match");
  });
});

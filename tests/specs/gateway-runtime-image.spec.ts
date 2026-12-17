import { createHash } from "node:crypto";
import { spawnSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const gate = resolve(import.meta.dirname, "../../gateway/verify-runtime-image.sh");
const roots: string[] = [];

type ImageShape = {
  bundledMattermost?: boolean;
  bundledCodex?: boolean;
  bundledParallel?: boolean;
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
  bundledMattermost = true,
  bundledCodex = true,
  bundledParallel = true,
  stagedPlugins = [],
  globalPackages = ["@anthropic-ai/claude-code", "@openai/codex"],
  tools = ["claude", "codex", "openshell"],
  chromium = true,
  ghLeaksSessionBus = false,
}: ImageShape = {}) {
  const root = mkdtempSync(join(tmpdir(), "gateway-runtime-image-"));
  roots.push(root);
  const globalRoot = join(root, "global");
  const runtimeRoot = join(root, "runtime-deps");
  const toolBin = join(root, "bin");
  mkdirSync(runtimeRoot, { recursive: true });
  mkdirSync(toolBin, { recursive: true });

  if (bundledMattermost) {
    const bundled = join(globalRoot, "openclaw", "dist", "extensions", "mattermost");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/mattermost" }));
  }
  if (bundledCodex) {
    const bundled = join(globalRoot, "openclaw", "dist", "extensions", "codex");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/codex" }));
  }
  if (bundledParallel) {
    const bundled = join(globalRoot, "openclaw", "dist", "extensions", "parallel");
    mkdirSync(bundled, { recursive: true });
    writeFileSync(join(bundled, "package.json"), JSON.stringify({ name: "@openclaw/parallel-plugin" }));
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
  it("passes a gateway image with bundled plugins and the agent CLIs", () => {
    const image = fakeImage();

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

  it("rejects managed Codex that could shadow the image-owned companion", () => {
    const result = verify("gateway", fakeImage({ stagedPlugins: ["parallel-plugin", "codex"] }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("@openclaw/codex must not be staged");
  });

  it.each(["@anthropic-ai/claude-code", "@openai/codex"])("rejects a missing global %s", (missing) => {
    const image = fakeImage({
      globalPackages: ["@anthropic-ai/claude-code", "@openai/codex"].filter((name) => name !== missing),
    });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`${missing} is absent`);
  });

  it.each(["claude", "codex", "openshell"])("rejects a non-executable %s launcher", (tool) => {
    const image = fakeImage({ tools: ["claude", "codex", "openshell"].filter((name) => name !== tool) });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`/${tool} is not executable`);
  });

  it.each(["gateway", "isolated"])("rejects a %s image whose openshell --version fails", (profile) => {
    const image = fakeImage();
    writeFileSync(join(image.env.OCTOGEE_TOOL_BIN_DIR, "openshell"), "#!/usr/bin/env bash\nexit 1\n");

    const result = verify(profile, { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("openshell --version failed");
  });

  it.each(["gateway", "isolated"])("rejects a %s image whose executable Claude launcher is an installer placeholder", (profile) => {
    const image = fakeImage();
    writeFileSync(join(image.env.OCTOGEE_TOOL_BIN_DIR, "claude"),
      'echo "Error: claude native binary not installed." >&2\nexit 1\n');

    const result = verify(profile, { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("claude --version failed");
  });

  it("rejects a globally installed @sparticuz/chromium payload", () => {
    const image = fakeImage();
    mkdirSync(join(image.globalRoot, "@sparticuz", "chromium"), { recursive: true });

    const result = verify("gateway", image.env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("@sparticuz/chromium must not be installed");
  });

  it.each(["gateway", "isolated"])("rejects a %s image whose gh auth token leaves a session bus daemon behind", (profile) => {
    const image = fakeImage({ ghLeaksSessionBus: true });

    const result = verify(profile, { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("gh auth token leaves dbus-daemon processes behind");
  });

  it("checks the gh that PATH resolves when no gh is named", () => {
    const image = fakeImage({ ghLeaksSessionBus: true });
    const { OCTOGEE_GH_BIN: ghBin, ...env } = image.env;

    const result = verify("gateway", { ...env, PATH: `${dirname(ghBin)}:${process.env.PATH ?? ""}` });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("gh auth token leaves dbus-daemon processes behind");
  });

  it("rejects an image without pgrep instead of counting no daemons", () => {
    const image = fakeImage();
    const bin = join(dirname(image.env.OCTOGEE_GH_BIN), "path-without-pgrep");
    mkdirSync(bin);
    for (const tool of ["bash", "env", "find", "mktemp", "rm", "tr", "wc"]) {
      symlinkSync(spawnSync("bash", ["-c", `command -v ${tool}`], { encoding: "utf8" }).stdout.trim(), join(bin, tool));
    }

    const result = verify("gateway", { ...image.env, PATH: bin });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("pgrep is required");
  });

  it("rejects a missing system chromium", () => {
    const result = verify("gateway", fakeImage({ chromium: false }).env);

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("chromium is not executable");
  });
});

describe("isolated runtime image gate", () => {
  it("passes when the toolchain catalog matches its recorded digests", () => {
    const image = fakeImage();

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).toContain("OpenClaw runtime image gate: PASS (isolated)");
  });

  it("does not require the toolchain catalog for the gateway profile", () => {
    const image = fakeImage();

    const result = verify("gateway", image.env);

    expect(result.status, result.stderr).toBe(0);
  });

  it.each([
    "OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256",
    "OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH",
    "OCTOGEE_BUILDER_TOOL_GROUPS_SHA256",
    "OCTOGEE_BUILDER_TOOL_GROUPS_PATH",
  ])("rejects a isolated image missing %s", (missing) => {
    const image = fakeImage();
    const toolchainEnv = Object.fromEntries(
      Object.entries(image.toolchainEnv).filter(([name]) => name !== missing),
    );

    const result = verify("isolated", { ...image.env, ...toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`${missing} is unset in the isolated image`);
  });

  it("rejects a toolchain lock that drifted from its recorded digest", () => {
    const image = fakeImage();
    writeFileSync(image.toolchainEnv.OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH, "{}\n");

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Isolated toolchain lock does not match");
  });

  it("rejects a tool group catalog that drifted from its recorded digest", () => {
    const image = fakeImage();
    writeFileSync(image.toolchainEnv.OCTOGEE_BUILDER_TOOL_GROUPS_PATH, "{}\n");

    const result = verify("isolated", { ...image.env, ...image.toolchainEnv });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Isolated tool groups do not match");
  });
});

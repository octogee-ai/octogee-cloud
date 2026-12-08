import { existsSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, expect, it, vi } from "vitest";
import { BOOT_ENTRYPOINTS, createDefaultBootFs, runGatewayBoot } from "../../lib/boot-phases/index.js";
import { createFakeChild, createMockBootDeps } from "./test-deps.js";

describe("boot-phases/index (runGatewayBoot orchestration)", () => {
  it("runs all shared boot phases in exact order and exits with OpenClaw death status", async () => {
    const openclaw = createFakeChild(500);
    const { deps, runMock, spawnBgMock, beginWorkspaceIdentityBootMock } = createMockBootDeps({
      env: {
        GATEWAY_CLASS: "shared",
        GATEWAY_ID: "gw-shared-1",
        OPENCLAW_GATEWAY_TOKEN: "tok-shared",
        BUILD_SHA: "sha-123",
      },
      fs: {
        isDirectory: vi.fn(() => true),
        isFile: vi.fn((p) =>
          p === "/home/node/.openclaw/openclaw.json" ||
          p === "/octogee/gateway/apply-gateway-class-policy.mjs" ||
          p === "/octogee/gateway/quarantine-user-cron-jobs.mjs",
        ),
      },
    });
    spawnBgMock.mockImplementation((cmd) => {
      if (cmd === "openclaw") return openclaw.handle;
      return createFakeChild().handle;
    });

    const bootPromise = runGatewayBoot(deps);
    await vi.waitFor(() => {
      expect(spawnBgMock).toHaveBeenCalledWith(
        "openclaw",
        ["gateway", "run", "--bind", "lan", "--port", "18789"],
        { env: deps.env },
      );
      expect(spawnBgMock).toHaveBeenCalledWith(
        "/octogee/gateway/shared-auxiliary-runner.sh",
        expect.arrayContaining(["fleet-controller"]),
        { env: deps.env },
      );
    });

    openclaw.exit(9);
    expect(await bootPromise).toBe(9);
    expect(beginWorkspaceIdentityBootMock).toHaveBeenCalledWith(deps.env);

    const ranScripts = runMock.mock.calls.map(([, args]) => args[0]);
    expect(ranScripts).toEqual([
      BOOT_ENTRYPOINTS.recoverLocks,
      "/octogee/gateway/apply-gateway-class-policy.mjs",
      BOOT_ENTRYPOINTS.preBootConfig,
      "/octogee/gateway/apply-gateway-class-policy.mjs",
      "/octogee/gateway/quarantine-user-cron-jobs.mjs",
      BOOT_ENTRYPOINTS.prepareOpenclawSqliteJournals,
      BOOT_ENTRYPOINTS.openclawBootSentinel,
      BOOT_ENTRYPOINTS.openclawBootSentinel,
      BOOT_ENTRYPOINTS.prestopFlush,
    ]);
  });

  it("starts the fresh held VM preflight provisioner without restoring owner state", async () => {
    const primarySupervisor = createFakeChild(600);
    const home = mkdtempSync(join(tmpdir(), "octogee-held-builder-"));
    const configDir = join(home, ".openclaw", "system_config");
    const imageExtensionsDir = join(home, "image-extensions");
    const runtimeDepsNpmDir = join(home, "image-npm");
    mkdirSync(imageExtensionsDir);
    mkdirSync(runtimeDepsNpmDir);
    const { deps, runMock, spawnBgMock, signalsControl } = createMockBootDeps({
      env: {
        GATEWAY_CLASS: "builder", GATEWAY_ID: "candidate", GATEWAY_RUNTIME_KIND: "gce-vm",
        OPENCLAW_GATEWAY_TOKEN: "candidate-token", GATEWAY_EPHEMERAL_HOME: "true", HOME: home,
      },
      paths: { homeDir: home, openclawDir: join(home, ".openclaw"), imageExtensionsDir, runtimeDepsNpmDir },
      fs: createDefaultBootFs(),
    });
    runMock.mockImplementation(async (_cmd, args) => {
      if (args.includes("--durable-rebuild-template")) {
        mkdirSync(configDir, { recursive: true });
        writeFileSync(join(configDir, "openclaw.json"), "{}");
      }
      return { status: 0, stdout: args[0] === BOOT_ENTRYPOINTS.userIdentity ? "alice\ndurable-rebuild-held\n" : "" };
    });
    spawnBgMock.mockImplementation((_cmd, args) =>
      args[1] === "surge-openclaw-supervisor" ? primarySupervisor.handle : createFakeChild().handle);

    try {
      const boot = runGatewayBoot(deps);
      try {
        await vi.waitFor(() => {
          expect(spawnBgMock.mock.calls.some(([, args]) => args.includes("fleet-controller"))).toBe(true);
        });
        expect(existsSync(join(configDir, ".git"))).toBe(false);
        expect(runMock.mock.calls.some(([cmd]) => cmd === deps.paths.gitBinary)).toBe(false);
      } finally {
        signalsControl.emit("SIGTERM");
        primarySupervisor.exit(0);
        expect(await boot).toBe(0);
      }
    } finally {
      rmSync(home, { recursive: true, force: true });
    }
    const scripts = runMock.mock.calls.map(([, args]) => args);
    expect(scripts).toContainEqual([BOOT_ENTRYPOINTS.preBootConfig, "--durable-rebuild-template", deps.paths.openclawTemplate]);
    for (const script of [BOOT_ENTRYPOINTS.claimEphemeralWriter, BOOT_ENTRYPOINTS.systemConfigRestore, BOOT_ENTRYPOINTS.configuredUserBootstrap,
      BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore, BOOT_ENTRYPOINTS.agentAnchorRestore]) {
      expect(scripts.some(args => args.includes(script))).toBe(false);
    }
  });

  it("runs all isolated boot phases in exact order and shuts down cleanly on SIGTERM", async () => {
    const primarySupervisor = createFakeChild(600);
    const { deps, runMock, spawnBgMock, signalsControl } = createMockBootDeps({
      env: {
        GATEWAY_CLASS: "builder",
        GATEWAY_PROFILE: "builder",
        GATEWAY_ID: "gw-iso-1",
        OPENCLAW_GATEWAY_TOKEN: "tok-iso",
        GATEWAY_EPHEMERAL_HOME: "true",
      },
      fs: {
        isDirectory: vi.fn(() => true),
        isFile: vi.fn((p) => p === "/octogee/gateway/apply-gateway-class-policy.mjs"),
      },
    });
    runMock.mockImplementation(async (_cmd, args) => {
      if (args[0] === BOOT_ENTRYPOINTS.userIdentity) return { status: 0, stdout: "alice\n" };
      return { status: 0, stdout: "" };
    });
    spawnBgMock.mockImplementation((_cmd, args) => {
      if (args[1] === "surge-openclaw-supervisor") return primarySupervisor.handle;
      return createFakeChild().handle;
    });

    const bootPromise = runGatewayBoot(deps);
    await vi.waitFor(() => {
      expect(spawnBgMock).toHaveBeenCalledWith(
        "/octogee/gateway/bundled-entrypoint-runner.sh",
        expect.arrayContaining(["system-config-watch"]),
        { env: deps.env },
      );
    });

    signalsControl.emit("SIGTERM");
    primarySupervisor.exit(0);
    expect(await bootPromise).toBe(0);

    const ranCommands = runMock.mock.calls.map(([cmd, args]) => [cmd, args[0]]);
    expect(ranCommands).toEqual([
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.userIdentity],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.cleanUserProjectPlaceholders],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.claimEphemeralWriter],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.recoverLocks],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.systemConfigRestore],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.configuredUserBootstrap],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.agentAnchorRestore],
      ["git", "-C"],
      ["git", "-C"],
      [deps.paths.nodeBinary, "/octogee/gateway/apply-gateway-class-policy.mjs"],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.preBootConfig],
      [deps.paths.nodeBinary, "/octogee/gateway/apply-gateway-class-policy.mjs"],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.ensureConfiguredAgentRuntimeDirs],
      ["/octogee/gateway/bundled-entrypoint-runner.sh", BOOT_ENTRYPOINTS.userClaim],
    ]);

    const bgNames = spawnBgMock.mock.calls.map(([, args]) => args[1] ?? args[0]);
    expect(bgNames).toEqual([
      "github-cli-auth",
      "surge-openclaw-supervisor",
      "fleet-controller",
      "isolated-toolchain-hydrator",
      "byosub-syncback",
      "system-config-watch",
      BOOT_ENTRYPOINTS.runnerMetricsExporter,
    ]);
  });
});

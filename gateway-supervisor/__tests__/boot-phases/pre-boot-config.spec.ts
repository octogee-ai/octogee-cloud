import { describe, expect, it, vi } from "vitest";
import {
  BOOT_ENTRYPOINTS,
  BootExit,
  applyInitialConfigPolicyAndIdentityBoot,
  publishGatewayTokenAndHarden,
  runPreBootConfigPatches,
} from "../../lib/boot-phases/index.js";
import { createMockBootDeps } from "./test-deps.js";

describe("boot-phases/pre-boot-config", () => {
  it("chmods config, runs apply-gateway-class-policy.mjs when present, and calls beginWorkspaceIdentityBoot", async () => {
    const { deps, runMock, beginWorkspaceIdentityBootMock } = createMockBootDeps({
      fs: { isFile: vi.fn((p) => p === "/octogee/gateway/apply-gateway-class-policy.mjs") },
    });

    await applyInitialConfigPolicyAndIdentityBoot(deps, "/home/node/.openclaw/openclaw.json");

    expect(deps.fs.chmod).toHaveBeenCalledWith("/home/node/.openclaw/openclaw.json", 0o600);
    expect(runMock).toHaveBeenCalledWith(
      deps.paths.nodeBinary,
      ["/octogee/gateway/apply-gateway-class-policy.mjs"],
      expect.objectContaining({ env: deps.env }),
    );
    expect(beginWorkspaceIdentityBootMock).toHaveBeenCalledWith(deps.env);
  });

  it("handles Secret Manager publish exit codes 0, 2 (fatal), transient warn, and missing GCP_PROJECT_ID", async () => {
    const noProject = createMockBootDeps({
      env: { GATEWAY_AUTH_SECRET_MANAGER_PUBLISH: "true" },
    });
    await publishGatewayTokenAndHarden(noProject.deps, {
      gatewayId: "gw-1",
      openclawConfigPath: "/home/node/.openclaw/openclaw.json",
    });
    expect(noProject.runMock).not.toHaveBeenCalled();
    expect(noProject.logs).toContain(
      "gateway auth token Secret Manager publish requested but GCP_PROJECT_ID is unset; skipping",
    );

    const setupIncomplete = createMockBootDeps({
      env: { GATEWAY_AUTH_SECRET_MANAGER_PUBLISH: "1", GCP_PROJECT_ID: "proj-1" },
    });
    setupIncomplete.runMock.mockResolvedValueOnce({ status: 2, stdout: "" });
    await expect(
      publishGatewayTokenAndHarden(setupIncomplete.deps, {
        gatewayId: "gw-1",
        openclawConfigPath: "/home/node/.openclaw/openclaw.json",
      }),
    ).rejects.toMatchObject({ exitCode: 1 } satisfies Partial<BootExit>);

    const transient = createMockBootDeps({
      env: { GATEWAY_AUTH_SECRET_MANAGER_PUBLISH: "true", GCP_PROJECT_ID: "proj-1" },
    });
    transient.runMock.mockResolvedValueOnce({ status: 1, stdout: "" });
    await publishGatewayTokenAndHarden(transient.deps, {
      gatewayId: "gw-1",
      openclawConfigPath: "/home/node/.openclaw/openclaw.json",
    });
    expect(transient.logs.some((line) => line.includes("WARN: publish-gateway-token.mjs exit=1"))).toBe(true);
    expect(transient.logs).toContain("File permissions hardened");
  });

  it("runs shared pre-boot patches, class policy, and user cron quarantine", async () => {
    const { deps, runMock } = createMockBootDeps({
      fs: { isFile: vi.fn(() => true) },
    });

    await runPreBootConfigPatches(deps, {
      gatewayClass: "shared",
      openclawConfigPath: "/home/node/.openclaw/openclaw.json",
    });

    expect(runMock.mock.calls.map(([, args]) => args)).toEqual([
      [BOOT_ENTRYPOINTS.preBootConfig],
      ["/octogee/gateway/apply-gateway-class-policy.mjs"],
      ["/octogee/gateway/quarantine-user-cron-jobs.mjs"],
    ]);
  });

  it("runs isolated pre-boot patches with --defer-builder-store-migration, tolerates non-fatal runtime dirs error, and marks overlay applied", async () => {
    const { deps, runMock, logs } = createMockBootDeps({
      fs: { isFile: vi.fn((p) => p === "/octogee/gateway/apply-gateway-class-policy.mjs") },
    });
    runMock
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 7, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" });

    await runPreBootConfigPatches(deps, {
      gatewayClass: "isolated",
      openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
    });

    expect(runMock.mock.calls.map(([, args]) => args)).toEqual([
      [BOOT_ENTRYPOINTS.preBootConfig, "--defer-builder-store-migration"],
      ["/octogee/gateway/apply-gateway-class-policy.mjs"],
      [BOOT_ENTRYPOINTS.ensureConfiguredAgentRuntimeDirs],
      [BOOT_ENTRYPOINTS.userClaim, "mark-overlay-applied"],
    ]);
    expect(logs.some((line) => line.includes("failed to initialize (exit 7)"))).toBe(true);
  });
});

import { describe, expect, it, vi } from "vitest";
import {
  BOOT_ENTRYPOINTS,
  BootExit,
  claimEphemeralWriterAndRecoverLocks,
  cleanUserProjectPlaceholders,
  resolveUserIdentity,
  restoreOrSeedRuntimeState,
} from "../../lib/boot-phases/index.js";
import { createMockBootDeps } from "./test-deps.js";

describe("boot-phases/identity-and-restore", () => {
  it("retries transient user-identity failures until claimed and skips shared gateways", async () => {
    const shared = createMockBootDeps();
    expect(
      await resolveUserIdentity(shared.deps, { gatewayClass: "shared", gatewayId: "gw-s" }),
    ).toBe("");
    expect(shared.runMock).not.toHaveBeenCalled();

    const isolated = createMockBootDeps();
    isolated.runMock
      .mockResolvedValueOnce({ status: 1, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "alice\n" });
    const slug = await resolveUserIdentity(isolated.deps, {
      gatewayClass: "isolated",
      gatewayId: "gw-i",
    });
    expect(slug).toBe("alice");
    expect(isolated.sleepMock).toHaveBeenCalledTimes(1);
    expect(isolated.logs).toContain("Pre-boot: User identity claimed for alice");
  });

  it("handles user-identity exit 72 (rebound VM) and exit 2 (fatal)", async () => {
    const headlessVm = createMockBootDeps({
      env: { GATEWAY_RUNTIME_KIND: "gce-vm", GATEWAY_COMPUTER_DESKTOP: "omarchy" },
    });
    headlessVm.runMock.mockResolvedValueOnce({ status: 72, stdout: "" });
    await expect(
      resolveUserIdentity(headlessVm.deps, { gatewayClass: "isolated", gatewayId: "gw-1" }),
    ).rejects.toMatchObject({ exitCode: 0 } satisfies Partial<BootExit>);

    const x11Vm = createMockBootDeps({
      env: { GATEWAY_RUNTIME_KIND: "gce-vm", GATEWAY_COMPUTER_DESKTOP: "x11" },
    });
    x11Vm.runMock.mockResolvedValueOnce({ status: 72, stdout: "" });
    await expect(
      resolveUserIdentity(x11Vm.deps, { gatewayClass: "isolated", gatewayId: "gw-1" }),
    ).rejects.toMatchObject({ exitCode: 72 } satisfies Partial<BootExit>);

    const conflict = createMockBootDeps();
    conflict.runMock.mockResolvedValueOnce({ status: 2, stdout: "" });
    await expect(
      resolveUserIdentity(conflict.deps, { gatewayClass: "isolated", gatewayId: "gw-1" }),
    ).rejects.toMatchObject({ exitCode: 2 } satisfies Partial<BootExit>);
  });

  it("runs clean-user-project-placeholders only on isolated and fails on non-zero exit", async () => {
    const shared = createMockBootDeps();
    await cleanUserProjectPlaceholders(shared.deps, "shared");
    expect(shared.runMock).not.toHaveBeenCalled();

    const isolated = createMockBootDeps();
    isolated.runMock.mockResolvedValueOnce({ status: 1, stdout: "" });
    await expect(cleanUserProjectPlaceholders(isolated.deps, "isolated")).rejects.toMatchObject({
      exitCode: 1,
    });
  });

  it("claims ephemeral writer when ephemeral and always recovers container locks with GATEWAY_CLASS", async () => {
    const { deps, runMock } = createMockBootDeps({ env: { GATEWAY_EPHEMERAL_HOME: "true" } });
    await claimEphemeralWriterAndRecoverLocks(deps, "isolated");
    expect(runMock).toHaveBeenNthCalledWith(
      1,
      deps.paths.bundledRunner,
      [BOOT_ENTRYPOINTS.claimEphemeralWriter],
      expect.objectContaining({ env: deps.env }),
    );
    expect(runMock).toHaveBeenNthCalledWith(
      2,
      deps.paths.bundledRunner,
      [BOOT_ENTRYPOINTS.recoverLocks],
      expect.objectContaining({ env: expect.objectContaining({ GATEWAY_CLASS: "isolated" }) }),
    );
  });

  it("runs all 4 isolated restore loops in order and aborts with exit 2 on runtime-state policy refusal", async () => {
    const happy = createMockBootDeps();
    happy.runMock
      .mockResolvedValueOnce({ status: 1, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" });

    await restoreOrSeedRuntimeState(happy.deps, {
      gatewayClass: "isolated",
      gatewayId: "gw-i",
      builderSlug: "alice",
      openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
    });

    expect(happy.runMock.mock.calls.map(([, args]) => args)).toEqual([
      [BOOT_ENTRYPOINTS.systemConfigRestore],
      [BOOT_ENTRYPOINTS.systemConfigRestore],
      [BOOT_ENTRYPOINTS.configuredUserBootstrap],
      [BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore, "--defer-builder-store-migration"],
      [BOOT_ENTRYPOINTS.agentAnchorRestore],
    ]);

    const refused = createMockBootDeps();
    refused.runMock
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 0, stdout: "" })
      .mockResolvedValueOnce({ status: 2, stdout: "" });
    await expect(
      restoreOrSeedRuntimeState(refused.deps, {
        gatewayClass: "isolated",
        gatewayId: "gw-i",
        builderSlug: "alice",
        openclawConfigPath: "/home/node/.openclaw/system_config/openclaw.json",
      }),
    ).rejects.toMatchObject({ exitCode: 2 });
  });

  it("seeds shared openclaw.json from template only when absent", async () => {
    const absent = createMockBootDeps({ fs: { isFile: vi.fn(() => false) } });
    await restoreOrSeedRuntimeState(absent.deps, {
      gatewayClass: "shared",
      gatewayId: "gw-s",
      builderSlug: "",
      openclawConfigPath: "/home/node/.openclaw/openclaw.json",
    });
    expect(absent.deps.fs.copyFile).toHaveBeenCalledWith(
      absent.deps.paths.openclawTemplate,
      "/home/node/.openclaw/openclaw.json",
    );

    const existing = createMockBootDeps({ fs: { isFile: vi.fn(() => true) } });
    await restoreOrSeedRuntimeState(existing.deps, {
      gatewayClass: "shared",
      gatewayId: "gw-s",
      builderSlug: "",
      openclawConfigPath: "/home/node/.openclaw/openclaw.json",
    });
    expect(existing.deps.fs.copyFile).not.toHaveBeenCalled();
  });
});

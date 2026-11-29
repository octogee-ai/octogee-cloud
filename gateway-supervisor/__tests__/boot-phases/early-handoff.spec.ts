import { describe, expect, it, vi } from "vitest";
import {
  BOOT_ENTRYPOINTS,
  BootExit,
  maybeHandoffX11Desktop,
  runSharedMaintenanceGate,
} from "../../lib/boot-phases/index.js";
import { createMockBootDeps } from "./test-deps.js";

describe("boot-phases/early-handoff", () => {
  it("runs shared-maintenance-startup when shared marker exists via lstat (including dangling symlink)", async () => {
    const { deps, runMock } = createMockBootDeps({
      fs: { lstat: vi.fn(() => ({ isSymbolicLink: () => true })) },
    });

    await runSharedMaintenanceGate(deps, "shared");
    expect(runMock).toHaveBeenCalledWith(
      deps.paths.bundledRunner,
      [BOOT_ENTRYPOINTS.sharedMaintenanceStartup],
      { env: deps.env },
    );
  });

  it("skips shared-maintenance-startup when marker is absent or gateway is isolated", async () => {
    const absent = createMockBootDeps();
    await runSharedMaintenanceGate(absent.deps, "shared");
    expect(absent.runMock).not.toHaveBeenCalled();

    const isolated = createMockBootDeps({
      fs: { lstat: vi.fn(() => ({ isSymbolicLink: () => false })) },
    });
    await runSharedMaintenanceGate(isolated.deps, "isolated");
    expect(isolated.runMock).not.toHaveBeenCalled();
  });

  it("propagates non-zero shared-maintenance-startup exit code", async () => {
    const { deps, runMock } = createMockBootDeps({
      fs: { lstat: vi.fn(() => ({ isSymbolicLink: () => false })) },
    });
    runMock.mockResolvedValueOnce({ status: 42, stdout: "" });

    await expect(runSharedMaintenanceGate(deps, "shared")).rejects.toMatchObject({
      exitCode: 42,
    } satisfies Partial<BootExit>);
  });

  it("execs hobby-checkpoint-gate.mjs when isolated x11 has OCTOGEE_CHECKPOINT_SLOT_ID", () => {
    const { deps, execveMock } = createMockBootDeps({
      env: {
        GATEWAY_COMPUTER_DESKTOP: "x11",
        OCTOGEE_CHECKPOINT_SLOT_ID: "slot-1",
      },
    });

    expect(() => maybeHandoffX11Desktop(deps, "isolated")).toThrow("execve-called");
    expect(execveMock).toHaveBeenCalledWith(
      deps.paths.nodeBinary,
      [deps.paths.nodeBinary, BOOT_ENTRYPOINTS.hobbyCheckpointGate],
      deps.env,
    );
  });

  it("execs octogee-hobby-desktop when isolated x11 has no checkpoint slot", () => {
    const { deps, execveMock } = createMockBootDeps({
      env: { GATEWAY_COMPUTER_DESKTOP: "x11" },
    });

    expect(() => maybeHandoffX11Desktop(deps, "isolated")).toThrow("execve-called");
    expect(execveMock).toHaveBeenCalledWith(
      deps.paths.hobbyDesktopBinary,
      [deps.paths.hobbyDesktopBinary],
      deps.env,
    );
  });

  it("does not hand off when already inside OCTOGEE_X11_SESSION=1 or non-x11 or shared", () => {
    const inSession = createMockBootDeps({
      env: { GATEWAY_COMPUTER_DESKTOP: "x11", OCTOGEE_X11_SESSION: "1" },
    });
    maybeHandoffX11Desktop(inSession.deps, "isolated");
    expect(inSession.execveMock).not.toHaveBeenCalled();

    const shared = createMockBootDeps({
      env: { GATEWAY_COMPUTER_DESKTOP: "x11" },
    });
    maybeHandoffX11Desktop(shared.deps, "shared");
    expect(shared.execveMock).not.toHaveBeenCalled();
  });
});

import { describe, expect, it, vi } from "vitest";
import {
  BOOT_ENTRYPOINTS,
  BootExit,
  awaitLifecycleExit,
  createProcessSupervisor,
  exitWhenOpenClawDies,
  startAuxiliaryRunners,
  startOpenClawRuntime,
} from "../../lib/boot-phases/index.js";
import { createFakeChild, createMockBootDeps } from "./test-deps.js";

describe("boot-phases/process-supervisor", () => {
  it("guards SIGTERM/SIGINT re-entry, forwards SIGTERM to children, and waits for primary OpenClaw", async () => {
    const { deps, logs, signalsControl } = createMockBootDeps();
    const supervisor = createProcessSupervisor(deps);
    const primary = createFakeChild(100);
    const aux = createFakeChild(101);
    supervisor.trackChild(primary.handle);
    supervisor.trackChild(aux.handle);
    supervisor.setPrimaryOpenClaw(primary.handle);

    signalsControl.emit("SIGTERM");
    signalsControl.emit("SIGINT");
    signalsControl.emit("SIGTERM");

    expect(logs.filter((line) => line.includes("received SIGTERM"))).toHaveLength(1);
    expect(primary.killedSignals).toEqual(["SIGTERM"]);
    expect(aux.killedSignals).toEqual(["SIGTERM"]);

    primary.exit(17);
    expect(await supervisor.waitForShutdown()).toBe(17);
    supervisor.dispose();
    expect(signalsControl.listenerCount("SIGTERM")).toBe(0);
    expect(signalsControl.listenerCount("SIGINT")).toBe(0);
  });

  it("starts shared OpenClaw, polls /startupz, runs boot sentinel healthy, and exits if OpenClaw dies early", async () => {
    const healthyCase = createMockBootDeps({ env: { BUILD_SHA: "abc" } });
    const child = createFakeChild(200);
    healthyCase.spawnBgMock.mockReturnValueOnce(child.handle);
    healthyCase.fetchMock
      .mockRejectedValueOnce(new Error("ECONNREFUSED"))
      .mockResolvedValueOnce({ ok: false })
      .mockResolvedValueOnce({ ok: true });

    const sup = createProcessSupervisor(healthyCase.deps);
    await startOpenClawRuntime(healthyCase.deps, sup, "shared");
    expect(healthyCase.runMock.mock.calls.map(([, args]) => args)).toEqual([
      [BOOT_ENTRYPOINTS.prepareOpenclawSqliteJournals],
      [BOOT_ENTRYPOINTS.openclawBootSentinel, "before-start"],
      [BOOT_ENTRYPOINTS.openclawBootSentinel, "healthy"],
    ]);
    expect(healthyCase.fetchMock.mock.calls.map(([url]) => url)).toEqual([
      "http://127.0.0.1:18789/startupz",
      "http://127.0.0.1:18789/startupz",
      "http://127.0.0.1:18789/startupz",
    ]);
    expect(healthyCase.spawnBgMock).toHaveBeenCalledWith(
      "openclaw",
      ["gateway", "run", "--bind", "lan", "--port", "18789"],
      { env: healthyCase.deps.env },
    );
    sup.dispose();

    const earlyDeath = createMockBootDeps();
    const dying = createFakeChild(201);
    earlyDeath.spawnBgMock.mockReturnValueOnce(dying.handle);
    earlyDeath.fetchMock.mockImplementationOnce(async () => {
      dying.exit(42);
      return { ok: false };
    });
    const sup2 = createProcessSupervisor(earlyDeath.deps);
    await expect(startOpenClawRuntime(earlyDeath.deps, sup2, "shared")).rejects.toMatchObject({
      exitCode: 42,
    } satisfies Partial<BootExit>);
    expect(earlyDeath.logs).toContain("OpenClaw exited before becoming healthy");
    sup2.dispose();
  });

  it("uses shared-auxiliary-runner.sh on shared and runs stamp-claude-first-run non-fatally on isolated", async () => {
    const shared = createMockBootDeps();
    const sharedSup = createProcessSupervisor(shared.deps);
    await startAuxiliaryRunners(shared.deps, sharedSup, "shared");
    const sharedCommands = shared.spawnBgMock.mock.calls.map(([cmd, args]) => [cmd, args]);
    expect(sharedCommands.every(([cmd]) => cmd === "/octogee/gateway/shared-auxiliary-runner.sh")).toBe(true);
    sharedSup.signalChildren();
    sharedSup.dispose();

    const isolated = createMockBootDeps({
      fs: { isFile: vi.fn((p) => p === "/octogee/gateway/stamp-claude-first-run.mjs") },
    });
    isolated.runMock.mockResolvedValueOnce({ status: 3, stdout: "" });
    const isoSup = createProcessSupervisor(isolated.deps);
    await startAuxiliaryRunners(isolated.deps, isoSup, "isolated");
    expect(isolated.logs).toContain("stamp-claude-first-run: non-fatal failure");
    isoSup.signalChildren();
    isoSup.dispose();
  });

  it("coerces exit 0 to 1 on OpenClaw death, runs 10s prestop-flush, and signals remaining children", async () => {
    const { deps, logs, runMock } = createMockBootDeps();
    const supervisor = createProcessSupervisor(deps);
    const openclaw = createFakeChild(300);
    const aux = createFakeChild(301);
    supervisor.trackChild(openclaw.handle);
    supervisor.trackChild(aux.handle);
    supervisor.setPrimaryOpenClaw(openclaw.handle);
    runMock.mockResolvedValueOnce({ status: 124, stdout: "", timedOut: true });

    const exitPromise = exitWhenOpenClawDies(deps, supervisor, openclaw.handle);
    openclaw.exit(0);
    const status = await exitPromise;

    expect(status).toBe(1);
    expect(runMock).toHaveBeenCalledWith(
      deps.paths.bundledRunner,
      [BOOT_ENTRYPOINTS.prestopFlush],
      { env: deps.env, timeoutMs: 100 },
    );
    expect(logs).toContain(
      "prestop-flush failed (exit 124) during the OpenClaw-death container exit",
    );
    expect(aux.killedSignals).toEqual(["SIGTERM"]);
    supervisor.dispose();
  });

  it("returns shutdown exit code on isolated awaitLifecycleExit", async () => {
    const { deps, signalsControl } = createMockBootDeps();
    const supervisor = createProcessSupervisor(deps);
    const primary = createFakeChild(400);
    supervisor.setPrimaryOpenClaw(primary.handle);

    const waitPromise = awaitLifecycleExit(deps, supervisor, "isolated");
    signalsControl.emit("SIGTERM");
    primary.exit(0);

    expect(await waitPromise).toBe(0);
    supervisor.dispose();
  });
});

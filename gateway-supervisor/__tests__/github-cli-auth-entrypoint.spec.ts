import { describe, expect, it, vi } from "vitest";
import { runGithubCliAuthConvergence } from "../entrypoints/github-cli-auth-hydrate.js";
import {
  createDefaultBootDeps,
  startOpenClawRuntime,
  type ProcessSupervisor,
  type SupervisedRunnerSpec,
} from "../lib/boot-phases/index.js";
import { GithubCliAuthError, type GithubCliAuthResult } from "../lib/github-cli-auth-hydrate.js";

describe("User GitHub credentials", () => {
  it("starts supervised GitHub auth convergence on every user boot before OpenClaw", async () => {
    const started: Array<{ kind: "runner" | "primary"; spec: SupervisedRunnerSpec }> = [];
    const supervisor: ProcessSupervisor = {
      shutdownSignal: new AbortController().signal,
      isShuttingDown: () => false,
      setPrimaryOpenClaw: vi.fn(),
      getPrimaryOpenClaw: () => null,
      trackChild: vi.fn(),
      superviseRunner: (spec) => { started.push({ kind: "runner", spec }); },
      supervisePrimaryRunner: (spec) => { started.push({ kind: "primary", spec }); },
      startMetricsExporter: vi.fn(),
      markExitingWithoutSignal: vi.fn(),
      signalChildren: vi.fn(),
      waitForShutdown: vi.fn(async () => 0),
      dispose: vi.fn(),
    };
    const deps = createDefaultBootDeps({ env: { BUILD_SHA: "test-sha" }, log: vi.fn() });

    await startOpenClawRuntime(deps, supervisor, "isolated");

    expect(started).toHaveLength(2);
    expect(started[0]).toMatchObject({
      kind: "runner",
      spec: {
        name: "github-cli-auth",
        restartDelayMs: 5_000,
        runnerCommand: "/octogee/gateway/bundled-entrypoint-runner.sh",
        entrypointPath: "/octogee/scripts/entrypoints/github-cli-auth-hydrate.ts",
      },
    });
    expect(started[1]).toMatchObject({
      kind: "primary",
      spec: {
        name: "surge-openclaw-supervisor",
        restartDelayMs: 5_000,
        entrypointPath: "/octogee/scripts/entrypoints/surge-openclaw-supervisor.ts",
      },
    });
  });

  it("retries failures, refreshes again, and stops on shutdown without exposing raw errors", async () => {
    const controller = new AbortController();
    const hydrate = vi.fn<() => Promise<GithubCliAuthResult>>()
      .mockRejectedValueOnce(new GithubCliAuthError("GitHub materialization failed: HTTP 503"))
      .mockRejectedValueOnce(new Error("raw-provider-secret"))
      .mockResolvedValueOnce("hydrated")
      .mockResolvedValue("cleared");
    const warn = vi.fn();
    const log = vi.fn();
    const wait = vi.fn(async () => {
      if (hydrate.mock.calls.length === 5) controller.abort();
    });

    await runGithubCliAuthConvergence({ signal: controller.signal, hydrate, wait, warn, log });

    expect(hydrate).toHaveBeenCalledTimes(5);
    expect(wait).toHaveBeenCalledTimes(5);
    expect(warn).toHaveBeenCalledWith(expect.stringContaining("HTTP 503"));
    expect(JSON.stringify(warn.mock.calls)).not.toContain("raw-provider-secret");
    expect(log).toHaveBeenCalledTimes(2);
  });

  it("does not schedule convergence on a shared gateway", async () => {
    const wait = vi.fn();
    await runGithubCliAuthConvergence({
      signal: new AbortController().signal,
      hydrate: vi.fn(async () => "skipped" as const),
      wait,
    });
    expect(wait).not.toHaveBeenCalled();
  });
});

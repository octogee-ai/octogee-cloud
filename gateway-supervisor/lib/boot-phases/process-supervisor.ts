import {
  BOOT_ENTRYPOINTS,
  BootExit,
  DEFAULT_HEALTH_FETCH_TIMEOUT_MS,
  DEFAULT_HEALTH_POLL_INTERVAL_MS,
  DEFAULT_PRESTOP_FLUSH_TIMEOUT_MS,
  DEFAULT_SUPERVISOR_RESTART_DELAY_MS,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  resolveEntrypoint,
  type BackgroundChildHandle,
  type BootDeps,
  type GatewayClass,
} from "./types.js";

const OPENCLAW_STARTUPZ_URL = "http://127.0.0.1:18789/startupz";

export interface SupervisedRunnerSpec {
  name: string;
  restartDelayMs: number;
  runnerCommand: string;
  entrypointPath: string;
}

export interface ProcessSupervisor {
  readonly shutdownSignal: AbortSignal;
  isShuttingDown: () => boolean;
  setPrimaryOpenClaw: (handle: BackgroundChildHandle | null) => void;
  getPrimaryOpenClaw: () => BackgroundChildHandle | null;
  trackChild: (handle: BackgroundChildHandle) => void;
  superviseRunner: (spec: SupervisedRunnerSpec) => void;
  supervisePrimaryRunner: (spec: SupervisedRunnerSpec) => void;
  startMetricsExporter: (runnerCommand: string) => void;
  markExitingWithoutSignal: () => void;
  signalChildren: () => void;
  waitForShutdown: () => Promise<number>;
  dispose: () => void;
}

export function createProcessSupervisor(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "sleep" | "log" | "signals" | "supervisorRestartDelayMs">,
): ProcessSupervisor {
  const shutdownController = new AbortController();
  const activeChildren = new Set<BackgroundChildHandle>();
  let shuttingDown = false;
  let primaryOpenClaw: BackgroundChildHandle | null = null;
  let resolveShutdown!: (code: number) => void;
  const shutdownPromise = new Promise<number>((resolve) => {
    resolveShutdown = resolve;
  });

  const signalChildren = (): void => {
    for (const child of activeChildren) {
      child.kill("SIGTERM");
    }
  };

  const onSignal = (): void => {
    if (shuttingDown) return;
    shuttingDown = true;
    deps.log("entrypoint: received SIGTERM — forwarding to children");
    shutdownController.abort();
    signalChildren();
    const primary = primaryOpenClaw;
    if (primary) {
      void primary.waitForExit().then((code) => resolveShutdown(code));
    } else {
      resolveShutdown(0);
    }
  };

  const offTerm = deps.signals.on("SIGTERM", onSignal);
  const offInt = deps.signals.on("SIGINT", onSignal);

  const trackChild = (handle: BackgroundChildHandle): void => {
    activeChildren.add(handle);
    void handle.waitForExit().finally(() => {
      activeChildren.delete(handle);
    });
  };

  const launchSuperviseLoop = (spec: SupervisedRunnerSpec, isPrimary: boolean): void => {
    const superviseEntrypoint = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.superviseRunner);
    const guardRestartDelayMs = deps.supervisorRestartDelayMs ?? DEFAULT_SUPERVISOR_RESTART_DELAY_MS;
    const args = [
      superviseEntrypoint,
      spec.name,
      `--restart-delay-ms=${spec.restartDelayMs}`,
      spec.runnerCommand,
      spec.entrypointPath,
    ];

    void (async () => {
      while (!shuttingDown) {
        const handle = deps.spawn.spawnBackground(spec.runnerCommand, args, { env: deps.env });
        trackChild(handle);
        if (isPrimary) primaryOpenClaw = handle;
        await handle.waitForExit();
        if (isPrimary && primaryOpenClaw === handle) primaryOpenClaw = null;
        if (shuttingDown) break;
        deps.log(`supervise-runner[${spec.name}] exited — restarting in 5s...`);
        await deps.sleep(guardRestartDelayMs, shutdownController.signal);
      }
    })();
  };

  const startMetricsExporter = (runnerCommand: string): void => {
    const metricsEntrypoint = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.runnerMetricsExporter);
    const guardRestartDelayMs = deps.supervisorRestartDelayMs ?? DEFAULT_SUPERVISOR_RESTART_DELAY_MS;

    void (async () => {
      while (!shuttingDown) {
        const handle = deps.spawn.spawnBackground(runnerCommand, [metricsEntrypoint], {
          env: deps.env,
        });
        trackChild(handle);
        await handle.waitForExit();
        if (shuttingDown) break;
        deps.log("runner-metrics-exporter exited — restarting in 5s...");
        await deps.sleep(guardRestartDelayMs, shutdownController.signal);
      }
    })();
  };

  return {
    get shutdownSignal() {
      return shutdownController.signal;
    },
    isShuttingDown: () => shuttingDown,
    setPrimaryOpenClaw: (handle) => {
      primaryOpenClaw = handle;
    },
    getPrimaryOpenClaw: () => primaryOpenClaw,
    trackChild,
    superviseRunner: (spec) => launchSuperviseLoop(spec, false),
    supervisePrimaryRunner: (spec) => launchSuperviseLoop(spec, true),
    startMetricsExporter,
    markExitingWithoutSignal: () => {
      shuttingDown = true;
    },
    signalChildren: () => {
      shutdownController.abort();
      signalChildren();
    },
    waitForShutdown: () => shutdownPromise,
    dispose: () => {
      offTerm();
      offInt();
    },
  };
}

async function runRequiredBundledScript(
  deps: Pick<BootDeps, "env" | "paths" | "spawn">,
  canonicalPath: string,
  extraArgs: string[],
  signal?: AbortSignal,
): Promise<void> {
  const script = resolveEntrypoint(deps.paths, canonicalPath);
  const result = await deps.spawn.run(deps.paths.bundledRunner, [script, ...extraArgs], {
    env: deps.env,
    signal,
  });
  if (result.status !== 0) {
    throw new BootExit(result.status);
  }
}

async function probeOpenClawHealth(
  deps: Pick<BootDeps, "fetch" | "healthFetchTimeoutMs">,
): Promise<boolean> {
  const timeoutMs = deps.healthFetchTimeoutMs ?? DEFAULT_HEALTH_FETCH_TIMEOUT_MS;
  try {
    const response = await deps.fetch(OPENCLAW_STARTUPZ_URL, {
      signal: AbortSignal.timeout(timeoutMs),
    });
    return response.ok;
  } catch {
    return false;
  }
}

async function waitForSharedOpenClawHealthy(
  deps: Pick<BootDeps, "fetch" | "sleep" | "log" | "healthFetchTimeoutMs" | "healthPollIntervalMs">,
  supervisor: ProcessSupervisor,
  openclaw: BackgroundChildHandle,
): Promise<void> {
  const pollIntervalMs = deps.healthPollIntervalMs ?? DEFAULT_HEALTH_POLL_INTERVAL_MS;

  while (true) {
    if (supervisor.isShuttingDown()) {
      throw new BootExit(await supervisor.waitForShutdown());
    }
    if (openclaw.hasExited()) {
      deps.log("OpenClaw exited before becoming healthy");
      throw new BootExit(await openclaw.waitForExit());
    }
    if (await probeOpenClawHealth(deps)) {
      return;
    }
    if (openclaw.hasExited()) {
      deps.log("OpenClaw exited before becoming healthy");
      throw new BootExit(await openclaw.waitForExit());
    }
    await Promise.race([
      deps.sleep(pollIntervalMs, supervisor.shutdownSignal),
      openclaw.waitForExit(),
    ]);
  }
}

export async function startOpenClawRuntime(
  deps: Pick<
    BootDeps,
    | "env"
    | "paths"
    | "spawn"
    | "fetch"
    | "sleep"
    | "log"
    | "healthFetchTimeoutMs"
    | "healthPollIntervalMs"
  >,
  supervisor: ProcessSupervisor,
  gatewayClass: GatewayClass,
): Promise<void> {
  const buildSha = deps.env.BUILD_SHA || "unknown";

  if (gatewayClass === GATEWAY_CLASS_ISOLATED) {
    supervisor.superviseRunner({
      name: "github-cli-auth",
      restartDelayMs: 5_000,
      runnerCommand: deps.paths.bundledRunner,
      entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.githubCliAuthHydrate),
    });
    deps.log(`Starting OpenClaw process supervisor (hold-capable isolated boot: ${buildSha})...`);
    supervisor.supervisePrimaryRunner({
      name: "surge-openclaw-supervisor",
      restartDelayMs: 5_000,
      runnerCommand: deps.paths.bundledRunner,
      entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.surgeOpenclawSupervisor),
    });
    return;
  }

  await runRequiredBundledScript(
    deps,
    BOOT_ENTRYPOINTS.prepareOpenclawSqliteJournals,
    [],
    supervisor.shutdownSignal,
  );
  await runRequiredBundledScript(
    deps,
    BOOT_ENTRYPOINTS.openclawBootSentinel,
    ["before-start"],
    supervisor.shutdownSignal,
  );
  deps.log(`Starting OpenClaw gateway... (build: ${buildSha})`);

  const openclaw = deps.spawn.spawnBackground(
    deps.paths.openclawBinary,
    ["gateway", "run", "--bind", "lan", "--port", "18789"],
    { env: deps.env },
  );
  supervisor.trackChild(openclaw);
  supervisor.setPrimaryOpenClaw(openclaw);

  await waitForSharedOpenClawHealthy(deps, supervisor, openclaw);

  await runRequiredBundledScript(
    deps,
    BOOT_ENTRYPOINTS.openclawBootSentinel,
    ["healthy"],
    supervisor.shutdownSignal,
  );
  deps.log("OpenClaw gateway healthy; starting auxiliary runners");
}

export async function startAuxiliaryRunners(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn" | "log">,
  supervisor: ProcessSupervisor,
  gatewayClass: GatewayClass,
): Promise<void> {
  const runnerCommand =
    gatewayClass === GATEWAY_CLASS_SHARED
      ? deps.paths.sharedAuxiliaryRunner
      : deps.paths.bundledRunner;

  supervisor.superviseRunner({
    name: "fleet-controller",
    restartDelayMs: 5_000,
    runnerCommand,
    entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.provisioner),
  });

  if (gatewayClass === GATEWAY_CLASS_ISOLATED) {
    supervisor.superviseRunner({
      name: "isolated-toolchain-hydrator",
      restartDelayMs: 30_000,
      runnerCommand,
      entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.isolatedToolchainHydrator),
    });
  }

  deps.log(
    "In-gateway project code runners disabled: previews and publishing use the isolated build service",
  );
  deps.log(
    "site-build-api disabled: site publishing runs through trusted CI/CD, not the gateway pod",
  );

  supervisor.superviseRunner({
    name: "byosub-syncback",
    restartDelayMs: 30_000,
    runnerCommand,
    entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.byosubSyncbackRunner),
  });

  if (gatewayClass === GATEWAY_CLASS_ISOLATED) {
    supervisor.superviseRunner({
      name: "system-config-watch",
      restartDelayMs: 5_000,
      runnerCommand,
      entrypointPath: resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.systemConfigWatch),
    });
  }

  supervisor.startMetricsExporter(runnerCommand);

  if (gatewayClass === GATEWAY_CLASS_ISOLATED && deps.fs.isFile(deps.paths.stampClaudeFirstRun)) {
    const stampResult = await deps.spawn.run(
      deps.paths.nodeBinary,
      [deps.paths.stampClaudeFirstRun],
      { env: deps.env, signal: supervisor.shutdownSignal },
    );
    if (stampResult.status !== 0) {
      deps.log("stamp-claude-first-run: non-fatal failure");
    }
  }
}

export async function exitWhenOpenClawDies(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "log" | "prestopFlushTimeoutMs">,
  supervisor: ProcessSupervisor,
  openclaw: BackgroundChildHandle,
): Promise<number> {
  const rawStatus = await openclaw.waitForExit();
  if (supervisor.isShuttingDown()) {
    return supervisor.waitForShutdown();
  }

  const exitStatus = rawStatus === 0 ? 1 : rawStatus;
  supervisor.markExitingWithoutSignal();
  deps.log(
    `FATAL: OpenClaw gateway process exited (status=${exitStatus}); exiting container so Kubernetes restarts it`,
  );

  const flushScript = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.prestopFlush);
  const flushResult = await deps.spawn.run(deps.paths.bundledRunner, [flushScript], {
    env: deps.env,
    timeoutMs: deps.prestopFlushTimeoutMs ?? DEFAULT_PRESTOP_FLUSH_TIMEOUT_MS,
  });
  if (flushResult.status !== 0) {
    deps.log(
      `prestop-flush failed (exit ${flushResult.status}) during the OpenClaw-death container exit`,
    );
  }

  supervisor.signalChildren();
  return exitStatus;
}

export async function awaitLifecycleExit(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "log" | "prestopFlushTimeoutMs">,
  supervisor: ProcessSupervisor,
  gatewayClass: GatewayClass,
): Promise<number> {
  if (gatewayClass === GATEWAY_CLASS_SHARED) {
    const openclaw = supervisor.getPrimaryOpenClaw();
    if (openclaw) {
      return exitWhenOpenClawDies(deps, supervisor, openclaw);
    }
  }
  return supervisor.waitForShutdown();
}

import * as path from "node:path";
import {
  BOOT_ENTRYPOINTS,
  BootExit,
  DEFAULT_RETRY_DELAY_MS,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  resolveEntrypoint,
  type BootDeps,
  type GatewayClass,
} from "./types.js";

const IDENTITY_FATAL_EXIT = 2;
const IDENTITY_REBOUND_EXIT = 72;
const RESTORE_FATAL_EXIT = 2;

export async function resolveUserIdentity(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "sleep" | "log" | "retryDelayMs">,
  options: {
    gatewayClass: GatewayClass;
    gatewayId: string;
    onDurableRebuildHeld?: () => void;
    signal?: AbortSignal;
  },
): Promise<string> {
  if (options.gatewayClass !== GATEWAY_CLASS_ISOLATED) return "";

  const retryDelayMs = deps.retryDelayMs ?? DEFAULT_RETRY_DELAY_MS;
  const script = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.userIdentity);
  deps.log(`Pre-boot: reading user identity for ${options.gatewayId}...`);

  while (!options.signal?.aborted) {
    const result = await deps.spawn.run(deps.paths.bundledRunner, [script], {
      env: deps.env,
      captureStdout: true,
      signal: options.signal,
    });
    if (result.status === 0) {
      const [builderSlug, mode] = result.stdout.trim().split("\n");
      if (mode === "durable-rebuild-held") options.onDurableRebuildHeld?.();
      deps.log(`Pre-boot: User identity claimed for ${builderSlug}`);
      return builderSlug;
    }
    if (result.status === IDENTITY_REBOUND_EXIT) {
      deps.log(`FATAL: User identity for ${options.gatewayId} belongs to a rebound VM`);
      const isHeadlessGceVm =
        deps.env.GATEWAY_RUNTIME_KIND === "gce-vm" &&
        deps.env.GATEWAY_COMPUTER_DESKTOP !== "x11";
      throw new BootExit(isHeadlessGceVm ? 0 : IDENTITY_REBOUND_EXIT);
    }
    if (result.status === IDENTITY_FATAL_EXIT) {
      deps.log(
        `FATAL: User identity for ${options.gatewayId} is unavailable or conflicts with this pod's claim`,
      );
      throw new BootExit(IDENTITY_FATAL_EXIT);
    }
    if (options.signal?.aborted) break;
    deps.log("Pre-boot: User identity unavailable; retrying in 5s...");
    await deps.sleep(retryDelayMs, options.signal);
  }

  throw new BootExit(0);
}

export async function cleanUserProjectPlaceholders(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "log">,
  gatewayClass: GatewayClass,
  signal?: AbortSignal,
): Promise<void> {
  if (gatewayClass !== GATEWAY_CLASS_ISOLATED) return;

  deps.log("Pre-boot: removing empty user project placeholders...");
  const script = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.cleanUserProjectPlaceholders);
  const result = await deps.spawn.run(deps.paths.bundledRunner, [script], {
    env: deps.env,
    signal,
  });
  if (result.status !== 0) {
    throw new BootExit(result.status);
  }
}

export async function claimEphemeralWriterAndRecoverLocks(
  deps: Pick<BootDeps, "env" | "paths" | "spawn">,
  gatewayClass: GatewayClass,
  signal?: AbortSignal,
): Promise<void> {
  if (deps.env.GATEWAY_EPHEMERAL_HOME === "true") {
    const claimScript = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.claimEphemeralWriter);
    const claimResult = await deps.spawn.run(deps.paths.bundledRunner, [claimScript], {
      env: deps.env,
      signal,
    });
    if (claimResult.status !== 0) {
      throw new BootExit(claimResult.status);
    }
  }

  const recoverScript = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.recoverLocks);
  const recoverResult = await deps.spawn.run(deps.paths.bundledRunner, [recoverScript], {
    env: { ...deps.env, GATEWAY_CLASS: gatewayClass },
    signal,
  });
  if (recoverResult.status !== 0) {
    throw new BootExit(recoverResult.status);
  }
}

async function runUntilSuccess(
  deps: Pick<BootDeps, "env" | "paths" | "spawn" | "sleep" | "log" | "retryDelayMs">,
  options: {
    script: string;
    args?: string[];
    startMessage: string;
    retryMessage: string;
    fatalExitCode?: number;
    fatalMessage?: string;
    signal?: AbortSignal;
  },
): Promise<void> {
  const retryDelayMs = deps.retryDelayMs ?? DEFAULT_RETRY_DELAY_MS;
  const resolvedScript = resolveEntrypoint(deps.paths, options.script);
  const fullArgs = [resolvedScript, ...(options.args ?? [])];
  deps.log(options.startMessage);

  while (!options.signal?.aborted) {
    const result = await deps.spawn.run(deps.paths.bundledRunner, fullArgs, {
      env: deps.env,
      signal: options.signal,
    });
    if (result.status === 0) return;
    if (options.fatalExitCode !== undefined && result.status === options.fatalExitCode) {
      if (options.fatalMessage) deps.log(options.fatalMessage);
      throw new BootExit(options.fatalExitCode);
    }
    if (options.signal?.aborted) break;
    deps.log(options.retryMessage);
    await deps.sleep(retryDelayMs, options.signal);
  }

  throw new BootExit(0);
}

export async function restoreOrSeedRuntimeState(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn" | "sleep" | "log" | "retryDelayMs">,
  options: {
    gatewayClass: GatewayClass;
    gatewayId: string;
    builderSlug: string;
    openclawConfigPath: string;
    durableRebuildHeld?: boolean;
    signal?: AbortSignal;
  },
): Promise<void> {
  if (options.gatewayClass === GATEWAY_CLASS_SHARED) {
    if (!deps.fs.isFile(options.openclawConfigPath)) {
      deps.fs.mkdir(path.dirname(options.openclawConfigPath));
      deps.fs.copyFile(deps.paths.openclawTemplate, options.openclawConfigPath);
      deps.log(`openclaw.json copied from raw template (gatewayId=${options.gatewayId})`);
    }
    return;
  }

  if (options.durableRebuildHeld) {
    await runUntilSuccess(deps, {
      script: BOOT_ENTRYPOINTS.preBootConfig,
      args: ["--durable-rebuild-template", deps.paths.openclawTemplate],
      startMessage: "Pre-boot: preparing the held fresh Builder configuration",
      retryMessage: "Pre-boot: held fresh Builder configuration failed",
      fatalExitCode: 1,
      signal: options.signal,
    });
    return;
  }

  await runUntilSuccess(deps, {
    script: BOOT_ENTRYPOINTS.systemConfigRestore,
    startMessage: `Pre-boot: restoring system_config for user slug ${options.builderSlug}...`,
    retryMessage: "Pre-boot: system_config restore unavailable; retrying in 5s...",
    signal: options.signal,
  });

  await runUntilSuccess(deps, {
    script: BOOT_ENTRYPOINTS.configuredUserBootstrap,
    startMessage: `Pre-boot: hydrating the configured user credential for ${options.gatewayId}...`,
    retryMessage: "Pre-boot: configured user credential unavailable; retrying in 5s...",
    signal: options.signal,
  });

  await runUntilSuccess(deps, {
    script: BOOT_ENTRYPOINTS.isolatedRuntimeStateRestore,
    args: ["--defer-builder-store-migration"],
    startMessage: `Pre-boot: restoring user OpenClaw runtime state for ${options.builderSlug}...`,
    retryMessage: "Pre-boot: Isolated runtime state restore unavailable; retrying in 5s...",
    fatalExitCode: RESTORE_FATAL_EXIT,
    fatalMessage:
      "FATAL: Isolated runtime state recovery stopped for a permanent local-state or policy refusal",
    signal: options.signal,
  });

  await runUntilSuccess(deps, {
    script: BOOT_ENTRYPOINTS.agentAnchorRestore,
    startMessage: `Pre-boot: landing recorded PostgreSQL agent anchors for ${options.builderSlug}...`,
    retryMessage: "Pre-boot: agent anchor record unavailable; retrying in 5s...",
    signal: options.signal,
  });
}

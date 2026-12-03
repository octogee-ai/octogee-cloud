import {
  maybeHandoffX11Desktop,
  runSharedMaintenanceGate,
} from "./early-handoff.js";
import {
  configureRuntimeEnv,
  prepareBaseEnvAndValidate,
  resolveRawGatewayClass,
} from "./env-and-class.js";
import {
  claimEphemeralWriterAndRecoverLocks,
  cleanUserProjectPlaceholders,
  resolveUserIdentity,
  restoreOrSeedRuntimeState,
} from "./identity-and-restore.js";
import {
  applyInitialConfigPolicyAndIdentityBoot,
  publishGatewayTokenAndHarden,
  runPreBootConfigPatches,
} from "./pre-boot-config.js";
import {
  awaitLifecycleExit,
  createProcessSupervisor,
  startAuxiliaryRunners,
  startOpenClawRuntime,
} from "./process-supervisor.js";
import {
  BootExit,
  createDefaultBootDeps,
  type BootDeps,
} from "./types.js";
import {
  ensureWorkspaceStructure,
  prepareCanonicalPluginRoots,
  projectImagePlugins,
  writeGiteaSshConfig,
} from "./workspace-fs.js";

export * from "./types.js";
export * from "./env-and-class.js";
export * from "./early-handoff.js";
export * from "./workspace-fs.js";
export * from "./identity-and-restore.js";
export * from "./pre-boot-config.js";
export * from "./process-supervisor.js";

export async function runGatewayBoot(deps: BootDeps = createDefaultBootDeps()): Promise<number> {
  const rawClass = resolveRawGatewayClass(deps.env);
  let supervisor: ReturnType<typeof createProcessSupervisor> | undefined;

  try {
    await runSharedMaintenanceGate(deps, rawClass);
    maybeHandoffX11Desktop(deps, rawClass);

    const { gatewayClass, openclawDir } = prepareBaseEnvAndValidate(deps);
    supervisor = createProcessSupervisor(deps);

    deps.log(`boot: gateway-image=${deps.env.BUILD_SHA || "unknown"}`);

    const { gatewayId } = ensureWorkspaceStructure(deps, openclawDir);
    let durableRebuildHeld = false;
    const builderSlug = await resolveUserIdentity(deps, {
      gatewayClass,
      gatewayId,
      onDurableRebuildHeld: () => { durableRebuildHeld = true; },
      signal: supervisor.shutdownSignal,
    });
    if (durableRebuildHeld) deps.env.OCTOGEE_DURABLE_REBUILD_HELD = "true";
    else delete deps.env.OCTOGEE_DURABLE_REBUILD_HELD;
    await cleanUserProjectPlaceholders(deps, gatewayClass, supervisor.shutdownSignal);
    writeGiteaSshConfig(deps, { gatewayClass, openclawDir, builderSlug });

    const { openclawConfigPath } = configureRuntimeEnv(deps, gatewayClass, openclawDir);
    if (!durableRebuildHeld) await claimEphemeralWriterAndRecoverLocks(deps, gatewayClass, supervisor.shutdownSignal);
    await restoreOrSeedRuntimeState(deps, {
      gatewayClass,
      gatewayId,
      builderSlug,
      openclawConfigPath,
      durableRebuildHeld,
      signal: supervisor.shutdownSignal,
    });

    await prepareCanonicalPluginRoots(deps, {
      gatewayClass,
      openclawDir,
      openclawConfigPath,
      durableRebuildHeld,
    });
    await applyInitialConfigPolicyAndIdentityBoot(
      deps,
      openclawConfigPath,
      supervisor.shutdownSignal,
    );
    await publishGatewayTokenAndHarden(deps, {
      gatewayId,
      openclawConfigPath,
      signal: supervisor.shutdownSignal,
    });
    projectImagePlugins(deps, openclawDir);
    if (!durableRebuildHeld) await runPreBootConfigPatches(deps, {
      gatewayClass,
      openclawConfigPath,
      signal: supervisor.shutdownSignal,
    });

    await startOpenClawRuntime(deps, supervisor, gatewayClass);
    await startAuxiliaryRunners(deps, supervisor, gatewayClass);
    return await awaitLifecycleExit(deps, supervisor, gatewayClass);
  } catch (error) {
    if (error instanceof BootExit) {
      if (supervisor?.isShuttingDown()) {
        return supervisor.waitForShutdown();
      }
      return error.exitCode;
    }
    throw error;
  } finally {
    supervisor?.dispose();
  }
}

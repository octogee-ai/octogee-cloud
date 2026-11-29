import {
  BOOT_ENTRYPOINTS,
  BootExit,
  GATEWAY_CLASS_ISOLATED,
  GATEWAY_CLASS_SHARED,
  resolveEntrypoint,
  type BootDeps,
  type GatewayClass,
} from "./types.js";

const BANNER_LINE = "████████████████████████████████████████████████████████████████";
const PUBLISH_SETUP_INCOMPLETE_EXIT = 2;

type PreBootConfigDeps = Pick<BootDeps, "env" | "paths" | "fs" | "spawn" | "log">;

async function runNodeScriptIfPresent(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn">,
  scriptPath: string,
  signal?: AbortSignal,
): Promise<void> {
  if (!deps.fs.isFile(scriptPath)) return;
  const result = await deps.spawn.run(deps.paths.nodeBinary, [scriptPath], {
    env: deps.env,
    signal,
  });
  if (result.status !== 0) {
    throw new BootExit(result.status);
  }
}

export async function applyInitialConfigPolicyAndIdentityBoot(
  deps: Pick<BootDeps, "env" | "paths" | "fs" | "spawn" | "beginWorkspaceIdentityBoot">,
  openclawConfigPath: string,
  signal?: AbortSignal,
): Promise<void> {
  deps.fs.chmod(openclawConfigPath, 0o600);
  await runNodeScriptIfPresent(deps, deps.paths.applyClassPolicy, signal);
  deps.beginWorkspaceIdentityBoot(deps.env);
}

function logPublishSetupIncomplete(log: (message: string) => void): void {
  log(BANNER_LINE);
  log("FATAL: GATEWAY_AUTH_PUBLISH_FAILED (setup-incomplete). Secret");
  log("shell missing, IAM missing, or Workload Identity misconfigured.");
  log("Gateway cannot be authenticated by chat-proxy until this is fixed.");
  log("Run: ./scripts/setup-secrets.sh --env=<env> to provision.");
  log("Crash-looping pod so the failure surfaces in kubectl events.");
  log(BANNER_LINE);
}

export async function publishGatewayTokenAndHarden(
  deps: PreBootConfigDeps,
  options: {
    gatewayId: string;
    openclawConfigPath: string;
    signal?: AbortSignal;
  },
): Promise<void> {
  const publishFlag = deps.env.GATEWAY_AUTH_SECRET_MANAGER_PUBLISH;
  if (publishFlag === "true" || publishFlag === "1") {
    if (!deps.env.GCP_PROJECT_ID) {
      deps.log(
        "gateway auth token Secret Manager publish requested but GCP_PROJECT_ID is unset; skipping",
      );
    } else {
      const result = await deps.spawn.run(deps.paths.nodeBinary, [deps.paths.publishGatewayToken], {
        env: deps.env,
        signal: options.signal,
      });
      if (result.status === 0) {
        deps.log(
          `gateway auth token published to Secret Manager (gateway-auth-token-${options.gatewayId})`,
        );
      } else if (result.status === PUBLISH_SETUP_INCOMPLETE_EXIT) {
        logPublishSetupIncomplete(deps.log);
        throw new BootExit(1);
      } else {
        deps.log(
          `WARN: publish-gateway-token.mjs exit=${result.status} (transient) — chat-proxy will reject upstream WS until the next successful publish; not crash-looping since gateway can serve ops traffic meanwhile`,
        );
      }
    }
  } else {
    deps.log(
      "skipping gateway auth token Secret Manager publish; gateway-edge uses the in-pod OPENCLAW_GATEWAY_TOKEN/device token",
    );
  }

  try {
    deps.fs.chmod(options.openclawConfigPath, 0o600);
  } catch {
  }
  deps.log("File permissions hardened");
}

async function runPreBootPatchStep(
  deps: PreBootConfigDeps,
  gatewayClass: GatewayClass,
  extraArgs: string[],
  signal?: AbortSignal,
): Promise<void> {
  deps.log("Pre-boot: applying env/runtime config patches...");
  const script = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.preBootConfig);
  const result = await deps.spawn.run(deps.paths.bundledRunner, [script, ...extraArgs], {
    env: { ...deps.env, GATEWAY_CLASS: gatewayClass },
    signal,
  });
  if (result.status !== 0) {
    throw new BootExit(result.status);
  }
  await runNodeScriptIfPresent(deps, deps.paths.applyClassPolicy, signal);
}

export async function runPreBootConfigPatches(
  deps: PreBootConfigDeps,
  options: {
    gatewayClass: GatewayClass;
    openclawConfigPath: string;
    signal?: AbortSignal;
  },
): Promise<void> {
  if (options.gatewayClass === GATEWAY_CLASS_SHARED) {
    if (deps.fs.isFile(options.openclawConfigPath)) {
      await runPreBootPatchStep(deps, options.gatewayClass, [], options.signal);
    }
    if (deps.fs.isFile(deps.paths.quarantineUserCronJobs)) {
      deps.log("Pre-boot: quarantining unsafe persisted user cron jobs...");
      await runNodeScriptIfPresent(deps, deps.paths.quarantineUserCronJobs, options.signal);
    }
    return;
  }

  await runPreBootPatchStep(
    deps,
    options.gatewayClass,
    ["--defer-builder-store-migration"],
    options.signal,
  );

  if (options.gatewayClass === GATEWAY_CLASS_ISOLATED) {
    deps.log("Pre-boot: initializing configured user agent runtime directories...");
    const runtimeDirsScript = resolveEntrypoint(
      deps.paths,
      BOOT_ENTRYPOINTS.ensureConfiguredAgentRuntimeDirs,
    );
    const runtimeDirsResult = await deps.spawn.run(deps.paths.bundledRunner, [runtimeDirsScript], {
      env: deps.env,
      signal: options.signal,
    });
    if (runtimeDirsResult.status !== 0) {
      deps.log(
        `⚠ configured user agent runtime directories failed to initialize (exit ${runtimeDirsResult.status}); the OpenClaw supervisor re-runs this before every start`,
      );
    }

    const userClaimScript = resolveEntrypoint(deps.paths, BOOT_ENTRYPOINTS.userClaim);
    const markResult = await deps.spawn.run(
      deps.paths.bundledRunner,
      [userClaimScript, "mark-overlay-applied"],
      { env: deps.env, signal: options.signal },
    );
    if (markResult.status !== 0) {
      throw new BootExit(markResult.status);
    }
  }
}

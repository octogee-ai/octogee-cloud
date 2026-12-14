import { isDeepStrictEqual } from "node:util";
import { readLiveImportAdmission, writeLiveImportAdmission, type LiveImportAdmission } from "../migration-staging.js";
import { log as provisionerLog } from "@octogee/core/config";
import type { LogContext } from "@octogee/shared/server/service-logger";
import * as os from "node:os";
import {
  type FinishRsyncImportRequestBody,
  type MigrationConfigTransferMode,
  type MigrationLoadStrategy,
  type MigrationRequestBody,
  type MigrationTransferMode,
  MIGRATION_TRANSFER_TIMEOUT_MS,
} from "@octogee/shared/types/fleet-controller";
import type { UserLifecycleAdapter } from "../user-lifecycle.js";
import { cloneMissingProjects } from "../user-lifecycle.js";
import {
  writeActivationManifest,
  captureTargetWorkspaceIdentities,
  privateProjectWorkspaceAgentIds,
  restoreTargetWorkspaceIdentities,
  validateTargetWorkspaceIdentities,
  assertTargetIdentityCustody,
  type TargetWorkspaceIdentities,
  type MigrationTargetIdentityCustody,
  readActivationManifest,
} from "../migration-activation-manifest.js";
import { NEEDS_FULL_ATTACH_FINGERPRINT, accountVerifyAppliedFingerprint, importReconciliationPending, pendingCloneAppliedFingerprint, pendingImportAppliedFingerprint } from "../pending-clone-fingerprint.js";
import {
  USER_SYSTEM_CONFIG_TRANSFER,
  ACTIVATION_MANIFEST_TRANSFER,
  type MigrationHandlerDeps,
  pauseSystemConfigWatchForUser,
  resumeSystemConfigWatchForUser,
  ensureMigrationGiteaKey,
  type MigrationImportMode,
  stagingIdentity,
  resolveOpenClawStateDir,
} from "./shared.js";

export async function releaseAgentForImport(
  deps: MigrationHandlerDeps,
  target: { activation: ConfiguredUserActivation | null; slug: string; heldTarget?: UserImportTarget },
  agentId: string,
  log: (message: string, fields?: LogContext) => void,
): Promise<void> {
  const { activation, slug, heldTarget } = target;
  if (heldTarget) {
    await assertSystemConfigImportHeld(deps, heldTarget);
    log(`[migration-rsync] OpenClaw is held for this boot; replacing ${agentId}'s database offline`);
    return;
  }
  if (activation && !activation.live) {
    if (!deps.surgeTargetOpenClawHeld) {
      throw new Error(`cannot replace agent ${agentId}'s database: Isolated target has no process gate status`);
    }
    if (await deps.surgeTargetOpenClawHeld(activation.request)) {
      log(`[migration-rsync] OpenClaw is held for this boot; replacing ${agentId}'s database offline`);
      return;
    }
  }
  if (!deps.adapter.releaseAgent) {
    throw new Error(`cannot replace agent ${agentId}'s database: this gateway cannot release agents`);
  }
  if (!activation?.live) {
    await deps.adapter.releaseAgent(slug, agentId);
    return;
  }
  try {
    await deps.adapter.releaseAgent(slug, agentId);
  } catch (error) {
    if (!(error instanceof Error) || !NATIVE_CLEANUP_INCOMPLETE.test(error.message)) throw error;
    log(`[migration-rsync] releasing ${agentId} left its native cleanup pending; resuming the deletion before replacing its database`);
    await deps.adapter.releaseAgent(slug, agentId);
  }
}

const NATIVE_CLEANUP_INCOMPLETE = /native cleanup incomplete/;

function importedActivationOptions(
  signal?: AbortSignal,
  migrationId?: string,
  beforeRuntimePublish?: () => Promise<void>,
  deferRuntimeVerification?: true,
  sharedToSharedRoster?: true,
) {
  if (!signal && !migrationId && !beforeRuntimePublish && !deferRuntimeVerification) return undefined;
  return {
    ...(signal ? { signal } : {}),
    ...(migrationId ? { migrationId } : {}),
    ...(beforeRuntimePublish ? { beforeRuntimePublish } : {}),
    ...(deferRuntimeVerification ? { deferRuntimeVerification } : {}),
    ...(sharedToSharedRoster ? { sharedToSharedRoster } : {}),
  };
}

async function importedWorkspaceIdentityRestore(input: { deps: MigrationHandlerDeps; slug: string; migrationId?: string; signal?: AbortSignal; beforeRuntimePublish?: () => Promise<void> }): Promise<(() => Promise<void>) | undefined> {
  if (input.beforeRuntimePublish) return input.beforeRuntimePublish;
  if (input.deps.adapter.isIsolatedGateway?.() !== false || !input.migrationId) return undefined;
  return sharedTargetWorkspaceRestore(input.deps, { migrationId: input.migrationId, slug: input.slug, mode: "final", rpcPhase: "finish-rsync-import" }, resolveOpenClawStateDir(), input.signal ?? AbortSignal.timeout(MIGRATION_TRANSFER_TIMEOUT_MS));
}

async function hydrateImportedProjects(
  deps: MigrationHandlerDeps,
  slug: string,
  loadStrategy: MigrationLoadStrategy,
): Promise<string[]> {
  if (
    loadStrategy === "standard" &&
    deps.adapter.projectCheckoutScope?.(slug) !== "workspace-only"
  ) {
    const { pending, deferred } = await cloneMissingProjects(deps.adapter, slug, { githubCheckouts: "defer" });
    if (deferred.length > 0) {
      deps.log?.(
        `[migration-http] GitHub checkouts for ${slug} hydrate after cutover, once this gateway holds the assignment: ${deferred.join(", ")}`,
      );
    }
    if (pending.length > 0) {
      throw new Error(
        `[migration-http] project checkout hydration incomplete for ${slug}: ${pending.join(", ")}`,
      );
    }
    return deferred;
  }
  return [];
}

export async function activateImportedUserForMigration(input: {
  deferRuntimeVerification?: true;
  sharedToSharedRoster?: true;
  deps: MigrationHandlerDeps;
  slug: string;
  mode: MigrationImportMode;
  migrationId?: string;
  loadStrategy?: MigrationLoadStrategy;
  signal?: AbortSignal;
  beforeRuntimePublish?: () => Promise<void>;
}): Promise<string | undefined> {
  const { deps, slug, mode, signal, loadStrategy = "standard" } = input;
  const beforeRuntimePublish = await importedWorkspaceIdentityRestore(input);
  await ensureMigrationGiteaKey(deps, slug, "target-activation");
  const fenceGeneration = mode === "default" ? await pauseSystemConfigWatchForUser(deps, slug) : undefined;
  const deferredCheckouts = await hydrateImportedProjects(deps, slug, loadStrategy);
  const sharedToSharedRoster = beforeRuntimePublish && input.migrationId?.startsWith("mig-") &&
    (input.sharedToSharedRoster || mode === "default") ? true : undefined;
  const options = importedActivationOptions(signal, input.migrationId, beforeRuntimePublish, input.deferRuntimeVerification, sharedToSharedRoster);
  const activation = options ? await deps.adapter.activateImportedUser(slug, options) : await deps.adapter.activateImportedUser(slug);
  recordImportedActivationFingerprint(deps, slug, activation, loadStrategy, deferredCheckouts.length > 0);
  if (loadStrategy === "expedited") {
    deps.log?.(`[migration-http] expedited activation defers project hydration slug=${slug}`);
  }
  if (mode === "default") {
    await resumeSystemConfigWatchForUser(deps, slug, fenceGeneration);
  }
  return activation.verificationPending;
}

export function recordImportedActivationFingerprint(
  deps: MigrationHandlerDeps,
  slug: string,
  activation: Awaited<ReturnType<UserLifecycleAdapter["activateImportedUser"]>>,
  loadStrategy: MigrationLoadStrategy,
  deferredCheckouts: boolean,
): void {
  const { appliedFingerprint, verificationPending } = activation;
  const record = (fingerprint: string): void => {
    const verify = fingerprint !== NEEDS_FULL_ATTACH_FINGERPRINT && deps.adapter.isIsolatedGateway?.() === false;
    deps.adapter.recordAppliedFingerprint?.(slug, verify ? accountVerifyAppliedFingerprint(fingerprint) : fingerprint);
  };
  if (loadStrategy === "expedited" || importReconciliationPending(appliedFingerprint)) {
    const receipt = verificationPending === undefined ? pendingImportAppliedFingerprint(appliedFingerprint) : undefined;
    record(receipt ?? NEEDS_FULL_ATTACH_FINGERPRINT);
    return;
  }
  record(deferredCheckouts ? pendingCloneAppliedFingerprint(appliedFingerprint) : appliedFingerprint);
}

export type UserImportTarget = { migrationId: string; slug: string; targetPodUid: string };

export interface ConfiguredUserActivation {
  request: UserImportTarget;
  live: boolean;
}

export async function configuredUserActivationRequest(
  deps: MigrationHandlerDeps,
  body: MigrationRequestBody,
  mode: MigrationTransferMode,
  configTransferMode: MigrationConfigTransferMode,
): Promise<ConfiguredUserActivation | null> {
  if (mode === "keys" || configTransferMode !== ACTIVATION_MANIFEST_TRANSFER ||
    deps.adapter.isIsolatedGateway?.() !== true) return null;
  if (deps.adapter.isConfiguredUser?.(body.slug) !== true) {
    throw new Error("import does not match the configured user");
  }
  const targetPodUid = process.env.POD_UID?.trim();
  if (!targetPodUid || !deps.reserveSurgeTarget || !deps.releaseSurgeReadiness || !deps.unreserveSurgeTarget ||
    !deps.surgeTargetLive || !deps.admitLiveSurgeTarget || !deps.liveSurgeTargetAssigned) {
    throw new Error("configured user activation requires its pod-bound process gate");
  }
  const request = { migrationId: body.migrationId, slug: body.slug, targetPodUid };
  return { request, live: await deps.surgeTargetLive(request) };
}

export async function assertSystemConfigImportHeld(
  deps: MigrationHandlerDeps,
  request: UserImportTarget,
): Promise<void> {
  if (process.env.POD_UID?.trim() !== request.targetPodUid ||
    deps.adapter.isIsolatedGateway?.() !== true || deps.adapter.isConfiguredUser?.(request.slug) !== true ||
    await deps.surgeTargetOpenClawHeld?.(request) !== true) {
    throw new Error("system-config import requires its reserved isolated target to remain held");
  }
}

export async function systemConfigImportTarget(
  deps: MigrationHandlerDeps,
  body: MigrationRequestBody,
  configTransferMode: MigrationConfigTransferMode,
): Promise<UserImportTarget | undefined> {
  if (configTransferMode !== USER_SYSTEM_CONFIG_TRANSFER) return undefined;
  const targetPodUid = process.env.POD_UID?.trim();
  if (!targetPodUid) throw new Error("system-config import requires its current isolated pod");
  const request = { migrationId: body.migrationId, slug: body.slug, targetPodUid };
  await assertSystemConfigImportHeld(deps, request);
  return request;
}

export function liveImportAdmission(deps: MigrationHandlerDeps, activation: ConfiguredUserActivation): Promise<LiveImportAdmission | null> {
  return readLiveImportAdmission(os.tmpdir(), stagingIdentity(deps, activation.request, ACTIVATION_MANIFEST_TRANSFER));
}

function recordLiveImportAdmission(
  deps: MigrationHandlerDeps,
  activation: ConfiguredUserActivation,
  decision: LiveImportAdmission,
): Promise<void> {
  return writeLiveImportAdmission(os.tmpdir(), stagingIdentity(deps, activation.request, ACTIVATION_MANIFEST_TRANSFER), decision);
}

export async function admitLiveConfiguredUserImport(
  deps: MigrationHandlerDeps,
  activation: ConfiguredUserActivation,
): Promise<void> {
  try {
    if (deps.adapter.userMountMarked?.(activation.request.slug) !== false) {
      throw new Error("live user import requires the configured user to be unmounted");
    }
    await deps.admitLiveSurgeTarget!(activation.request);
  } catch (error) {
    if (await liveImportAdmission(deps, activation) !== "admitted") await recordLiveImportAdmission(deps, activation, "refused");
    throw error;
  }
  await recordLiveImportAdmission(deps, activation, "admitted");
  (deps.log ?? provisionerLog)(
    `[migration-rsync] importing into live user OpenClaw migrationId=${activation.request.migrationId} slug=${activation.request.slug}`,
  );
}

async function activateUserDefaultAgent(
  deps: MigrationHandlerDeps,
  slug: string,
  signal: AbortSignal,
  loadStrategy: MigrationLoadStrategy,
  opts: { deferRuntimeVerification?: true; migrationId?: string },
): Promise<string | undefined> {
  const verificationPending = await activateImportedUserForMigration({
    ...opts,
    deps,
    slug,
    mode: "final",
    loadStrategy,
    signal,
  });
  signal.throwIfAborted();
  return verificationPending;
}

async function activateConfiguredUserImport(
  deps: MigrationHandlerDeps,
  activation: ConfiguredUserActivation,
  signal: AbortSignal,
  loadStrategy: MigrationLoadStrategy,
  deferRuntimeVerification?: true,
): Promise<string | undefined> {
  if (activation.live) {
    signal.throwIfAborted();
    return activateUserDefaultAgent(deps, activation.request.slug, signal, loadStrategy, {
      deferRuntimeVerification, migrationId: activation.request.migrationId,
    });
  }
  const { request } = activation;
  let cancellation: Promise<void> | null = null;
  let cancellationFailure: Error | null = null;
  const cancel = (): void => {
    cancellation ??= Promise.resolve().then(() => deps.unreserveSurgeTarget!(request)).then(
      () => undefined,
      (error: unknown) => { cancellationFailure = error instanceof Error ? error : new Error(String(error)); },
    );
  };
  signal.addEventListener("abort", cancel, { once: true });
  try {
    signal.throwIfAborted();
    const releaseStartedAt = Date.now();
    await deps.releaseSurgeReadiness!({
      migrationId: request.migrationId,
      targetPodUid: request.targetPodUid,
      importSlug: request.slug,
    });
    (deps.log ?? provisionerLog)(
      `[migration-rsync] isolated-release migrationId=${request.migrationId} slug=${request.slug}`,
      { durationMs: Date.now() - releaseStartedAt },
    );
    signal.throwIfAborted();
    return await activateUserDefaultAgent(deps, request.slug, signal, loadStrategy, { deferRuntimeVerification });
  } catch (error) {
    (deps.log ?? provisionerLog)(
      `[migration-rsync] User activation failed migrationId=${request.migrationId} slug=${request.slug}: ` +
      `${error instanceof Error ? error.message : String(error)}`,
    );
    cancel();
    await cancellation;
    if (cancellationFailure) {
      throw new AggregateError([error, cancellationFailure], "User activation failed and could not be cancelled");
    }
    throw error;
  } finally {
    signal.removeEventListener("abort", cancel);
  }
}

export function targetIdentityCustody(deps: MigrationHandlerDeps, body: FinishRsyncImportRequestBody, uid: string): MigrationTargetIdentityCustody {
  const podUid = process.env.POD_UID?.trim();
  if (!podUid) throw new Error("target identity requires its current pod");
  const custody = { migrationId: body.migrationId, uid, gatewayId: deps.gatewayId, podUid };
  assertTargetIdentityCustody(custody, custody);
  return custody;
}

export async function sharedTargetWorkspaceRestore(deps: MigrationHandlerDeps, body: FinishRsyncImportRequestBody, importDir: string, signal: AbortSignal, stageDir?: string): Promise<(() => Promise<void>) | undefined> {
  if (deps.adapter.isIsolatedGateway?.() !== false) return undefined;
  signal.throwIfAborted();
  return sharedManifestWorkspaceRestore({ deps, body, importDir, signal, stageDir });
}

type TargetWorkspaceRestoreInput = { deps: MigrationHandlerDeps; body: FinishRsyncImportRequestBody; importDir: string; signal: AbortSignal; stageDir?: string };

async function sharedManifestWorkspaceRestore({ deps, body, importDir, signal, stageDir }: TargetWorkspaceRestoreInput): Promise<() => Promise<void>> {
  const readAuthority = deps.adapter.targetMigrationIdentityCustody;
  if (!readAuthority) throw new Error("Shared target requires current migration identity authority");
  const authority = await readAuthority(body.slug, body.migrationId), custody = authority.custody;
  assertTargetIdentityCustody(custody, targetIdentityCustody(deps, body, custody.uid));
  const incoming = await readActivationManifest(stageDir ?? importDir, body.slug);
  const agentIds = [incoming.agentId, ...incoming.projectAgents.map(agent => agent.agentId)];
  const previous = stageDir ? await readActivationManifest(importDir, body.slug).catch((error: NodeJS.ErrnoException) => { if (error.code === "ENOENT") { return null; } throw error; }) : incoming;
  const prior = previous?.targetWorkspaceIdentities;
  let capture: TargetWorkspaceIdentities;
  if (prior?.migrationId === body.migrationId) {
    assertTargetIdentityCustody(prior, custody);
    const withoutCapture = (manifest: typeof incoming) => { const rest = { ...manifest }; delete rest.targetWorkspaceIdentities; return rest; };
    if (!isDeepStrictEqual(withoutCapture(previous!), withoutCapture(incoming))) throw new Error("Shared target activation manifest changed");
    capture = validateTargetWorkspaceIdentities(prior, body.slug, agentIds);
  } else {
    if (!stageDir) throw new Error("Shared target requires original workspace identity retransmission");
    capture = await captureTargetWorkspaceIdentities(body.slug, agentIds, stageDir, custody, privateProjectWorkspaceAgentIds(incoming));
  }
  const retained = { ...incoming, targetWorkspaceIdentities: capture };
  if (stageDir) {
    await writeActivationManifest(importDir, retained);
    await writeActivationManifest(stageDir, retained);
  }
  const assertCurrent = async () => {
    signal.throwIfAborted();
    if (!isDeepStrictEqual(await readAuthority(body.slug, body.migrationId), authority)) throw new Error("Shared target migration identity authority changed");
    assertTargetIdentityCustody(custody, targetIdentityCustody(deps, body, custody.uid));
    if (!isDeepStrictEqual(await readActivationManifest(importDir, body.slug), retained)) throw new Error("Shared target workspace identity capture changed");
    signal.throwIfAborted();
  };
  await assertCurrent();
  return () => restoreTargetWorkspaceIdentities(capture, body.slug, agentIds, importDir, { custody, assertCurrent, privateWorkspaces: privateProjectWorkspaceAgentIds(incoming) });
}

export async function activateFinishedRsyncImport(input: {
  deps: MigrationHandlerDeps;
  body: FinishRsyncImportRequestBody;
  configTransferMode: MigrationConfigTransferMode;
  loadStrategy: MigrationLoadStrategy;
  signal: AbortSignal;
  beforeRuntimePublish?: () => Promise<void>;
}): Promise<string | undefined> {
  const { deps, body, configTransferMode, loadStrategy, signal } = input;
  deps.adapter.markUserMigratingIn?.(body.slug);
  if (configTransferMode === ACTIVATION_MANIFEST_TRANSFER) {
    await pauseSystemConfigWatchForUser(deps, body.slug);
    const activation = await configuredUserActivationRequest(deps, body, "final", configTransferMode);
    let verificationPending: string | undefined;
    if (activation) {
      verificationPending = await activateConfiguredUserImport(deps, activation, signal, loadStrategy, body.acknowledgeBuilderHandoff ?? body.preserveSource);
    } else {
      verificationPending = await activateImportedUserForMigration({
        deps,
        slug: body.slug,
        migrationId: body.migrationId,
        mode: "final",
        loadStrategy,
        signal,
        beforeRuntimePublish: input.beforeRuntimePublish,
        ...(input.beforeRuntimePublish && !body.preserveSource
          ? { sharedToSharedRoster: true }
          : {}),
      });
    }
    deps.adapter.writeMountMarker?.(body.slug);
    deps.adapter.onMounted?.(body.slug);
    return verificationPending;
  }
  return undefined;
}

export async function assertLiveUserUnassigned(deps: MigrationHandlerDeps, activation: ConfiguredUserActivation): Promise<void> {
  if (await deps.liveSurgeTargetAssigned!(activation.request)) {
    throw new Error("cannot remove a live user that its assignment serves");
  }
}

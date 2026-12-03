import { isDeepStrictEqual } from "node:util";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { assertSharedDurableUnmountReceiptAvailable, readCompletedSharedUnmount, recordCompletedSharedUnmount, sharedUnmountIdentity } from "../fresh-runtime-stores.js";
import { clearMigrationStaging } from "../migration-staging.js";
import { log as provisionerLog } from "@octogee/core/config";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { Response, RequestHandler } from "express";
import * as os from "node:os";
import type { UnmountRequestBody, UnmountResponse } from "@octogee/shared/types/fleet-controller";
import type { RemoveUserResult } from "../user-lifecycle.js";
import { dlog } from "../config.js";
import { OpenclawWireError } from "../gateway-rpc.js";
import {
  USER_SYSTEM_CONFIG_TRANSFER,
  ACTIVATION_MANIFEST_TRANSFER,
  type MigrationHandlerDeps,
  removeUserWithSystemConfigWatchPaused,
  parseAndVerifyJsonBody,
  releaseVoiceHold,
  resolveOpenClawStateDir,
  stagingIdentity,
} from "./shared.js";
import { rsyncImportSessions, rsyncImportFlags, stopRsyncSession, migrationImportBusy } from "./import-sessions.js";
import {
  type ConfiguredUserActivation,
  configuredUserActivationRequest,
  liveImportAdmission,
  assertLiveUserUnassigned,
} from "./target-activation.js";

async function prepareUnmountedImport(
  deps: MigrationHandlerDeps,
  body: UnmountRequestBody,
  activation: ConfiguredUserActivation | null,
): Promise<boolean> {
  if (activation) {
    if (!activation.live) return true;
    if (await liveImportAdmission(deps, activation) === "refused") return false;
    await assertLiveUserUnassigned(deps, activation);
  }
  await clearUnmountedImportStaging(deps, body);
  return true;
}

async function removeUnmountedUserImport(
  deps: MigrationHandlerDeps,
  body: UnmountRequestBody,
  activation: ConfiguredUserActivation | null,
): Promise<RemoveUserResult> {
  const { slug } = body;
  let result: RemoveUserResult | undefined;
  const remove = async (assertCurrent?: () => Promise<void>) => {
    if (assertCurrent) {
      for (const session of rsyncImportSessions.values()) {
        if (session.migrationId === body.migrationId && session.slug === slug) await stopRsyncSession(session);
      }
      await assertCurrent();
      await clearUnmountedImportStaging(deps, body);
    }
    result = await removeUserWithSystemConfigWatchPaused({
      deps, slug,
      remove: () => assertCurrent && activation
        ? deps.adapter.removeImportedUserBySlug!(slug, undefined, undefined, { ...activation.request, assertCurrent })
        : deps.adapter.removeImportedUserBySlug!(slug),
    });
  };
  if (activation) {
    const state = await deps.unreserveSurgeTarget!(activation.request, remove);
    if (state.role !== "normal") throw new Error("User import cleanup did not release its target custody");
    if (activation.live && state.mode !== "permitted") throw new Error("live user cleanup did not restart its prelaunch OpenClaw");
  } else await remove();
  if (!result) throw new Error("User import cleanup was not executed before unreserve");
  return result;
}

function validSharedErasureUnmount(deps: MigrationHandlerDeps, body: UnmountRequestBody): boolean {
  const coverage = body.agentStoreErasure;
  return Boolean(coverage && deps.gatewayId.startsWith("shared-") && !deps.adapter.isIsolatedGateway?.() &&
    (coverage.durableSource === undefined || coverage.durableSource === true) &&
    typeof coverage.podUid === "string" && coverage.podUid && coverage.podUid === process.env.POD_UID &&
    Array.isArray(coverage.agentIds) && coverage.agentIds.length <= 512 &&
    coverage.agentIds.every(id => typeof id === "string" && agentIdBelongsToSlug(id, body.slug)) &&
    new Set(coverage.agentIds).size === coverage.agentIds.length);
}

async function completeSharedErasureUnmount(deps: MigrationHandlerDeps, body: UnmountRequestBody, res: Response): Promise<void> {
  if (!validSharedErasureUnmount(deps, body)) {
    res.status(400).json({ error: "invalid Shared user erasure coverage or pod identity" });
    return;
  }
  const coverage = body.agentStoreErasure!;
  const stateDir = resolveOpenClawStateDir();
  const identity = coverage.durableSource ? sharedUnmountIdentity(body.migrationId, body.slug, coverage) : undefined;
  if (identity && await readCompletedSharedUnmount(stateDir, identity)) {
    if (deps.getMountedUsers?.().includes(body.slug) !== false) throw new Error("Shared durable unmount receipt no longer matches the mounted users");
    res.status(200).json({ migrationId: body.migrationId, slug: body.slug, unmounted: false,
      agentStoreErasure: coverage } satisfies UnmountResponse);
    return;
  }
  if (!deps.adapter.removeImportedUserBySlug) throw new Error("Shared user erasure requires Native user cleanup");
  if (identity) await assertSharedDurableUnmountReceiptAvailable(stateDir);
  const result = await removeUserWithSystemConfigWatchPaused({ deps, slug: body.slug,
    remove: () => deps.adapter.removeImportedUserBySlug!(body.slug, undefined, undefined, undefined, coverage.agentIds) });
  if (result.retained || !Array.isArray(result.releasedAgentIds) ||
      !isDeepStrictEqual([...result.releasedAgentIds].sort(), [...coverage.agentIds].sort())) {
    throw new Error("Shared user erasure did not confirm exact Native agent cleanup");
  }
  deps.adapter.onUnmounted?.(body.slug);
  if (identity) await recordCompletedSharedUnmount(stateDir, identity);
  res.status(200).json({ migrationId: body.migrationId, slug: body.slug, unmounted: result.wasMounted,
    agentStoreErasure: coverage } satisfies UnmountResponse);
}

async function clearUnmountedImportStaging(deps: MigrationHandlerDeps, body: UnmountRequestBody): Promise<void> {
  await clearMigrationStaging(os.tmpdir(), stagingIdentity(deps, body, ACTIVATION_MANIFEST_TRANSFER));
  await clearMigrationStaging(os.tmpdir(), stagingIdentity(deps, body, USER_SYSTEM_CONFIG_TRANSFER));
}

async function unmountImportedUser(
  deps: MigrationHandlerDeps,
  body: UnmountRequestBody,
  activation: ConfiguredUserActivation | null,
): Promise<UnmountResponse> {
  if (!deps.adapter.removeImportedUserBySlug) throw new Error("unmount requires imported-user removal");
  const { slug, migrationId } = body;
  const result = await removeUnmountedUserImport(deps, body, activation);
  if (result.wasMounted) deps.adapter.onUnmounted?.(slug);
  await releaseVoiceHold(deps, slug, migrationId);
  dlog(
    `[migration-http] 🟢 unmount migrationId=${migrationId} slug=${slug} wasMounted=${result.wasMounted} steps=${result.steps.join(",")}`,
  );
  return { migrationId, slug, unmounted: result.wasMounted };
}

export function createUnmountHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<UnmountRequestBody>(req, res, deps, log);
    if (!body) return;

    const user = deps.adapter.isIsolatedGateway?.() === true;
    if (user && migrationImportBusy()) {
      res.status(409).json({ error: "migration import is still in progress" });
      return;
    }
    if (user) rsyncImportFlags.aborting = true;
    try {
      if (body.agentStoreErasure !== undefined) {
        await completeSharedErasureUnmount(deps, body, res);
        return;
      }
      const activation = await configuredUserActivationRequest(deps, body, "final", ACTIVATION_MANIFEST_TRANSFER);
      if (!await prepareUnmountedImport(deps, body, activation)) {
        log(`[migration-http] unmount left the live user untouched: import was never admitted migrationId=${body.migrationId} slug=${body.slug}`);
        res.status(200).json({ migrationId: body.migrationId, slug: body.slug, unmounted: false } satisfies UnmountResponse);
        return;
      }
      res.status(200).json(await unmountImportedUser(deps, body, activation));
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-http] 🔴 unmount migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({
        error: "unmount failed",
        message,
        ...(err instanceof OpenclawWireError ? { code: err.code } : {}),
      });
    } finally {
      if (user) rsyncImportFlags.aborting = false;
    }
  });
}

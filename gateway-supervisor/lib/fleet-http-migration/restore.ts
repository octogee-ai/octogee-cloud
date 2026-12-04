import { createChannelSessionMattermostClient } from "@octogee/core/channels/channel-session-model-control";
import { verifyRestoredConversation } from "../durable-conversation-restore.js";
import { createFleetBrokerClient } from "../fleet-broker-client.js";
import { verifyPinnedWorkspaceBlobs } from "@octogee/core/project-blob-materialization";
import { acknowledgedWorkspaceCommitIsCurrent, materializeAcknowledgedWorkspaceCommit, readAcknowledgedWorkspaceAssetManifest } from "../git.js";
import { readConfigRestoreOmissions, readDurableConfigProjectionOmissions } from "../system-config.js";
import { runHeldSourceReconcile } from "../held-native-source-reconcile.js";
import type { FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import { isDeepStrictEqual } from "node:util";
import { projectCheckoutEnabled } from "@octogee/shared/types/project";
import { CUSTOMERS_DIR, OPENCLAW_DIR, log as provisionerLog } from "@octogee/core/config";
import { withLogContext } from "@octogee/shared/server/service-logger";
import type { Request, Response, RequestHandler } from "express";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import type {
  RestoreMigrationRequestBody,
  RestoreMigrationResponse,
  RuntimeConfigRestoreOmission,
  HeldNativeSourceReconcileRequest,
} from "@octogee/shared/types/fleet-controller";
import { isValidProjectId } from "@octogee/shared/types/identity";
import { heldNativeSourceReconcileJobId } from "../fleet-signature.js";
import type { UserLifecycleAdapter } from "../user-lifecycle.js";
import { restoreUserRuntimeFromSnapshot, type RestoreUserRuntimeResult, type UserSnapshot } from "../user-lifecycle.js";
import { pendingCloneAppliedFingerprint } from "../pending-clone-fingerprint.js";
import {
  type MigrationHandlerDeps,
  pauseSystemConfigWatchForUser,
  parseAndVerifyJsonBody,
  isRecord,
  waitForVoiceDrain,
} from "./shared.js";
import { hasQuietTargetImportState } from "./import-sessions.js";
import { verifyMigrationResponse } from "./verify.js";

function restoreProjectCheckoutScope(value: unknown): UserSnapshot["projectCheckoutScope"] {
  return value === "workspace-and-projects" || value === "workspace-only" ? value : undefined;
}

const RESTORE_SNAPSHOT_MISMATCH = "snapshot mismatch";
const RESTORE_SNAPSHOT_WITHOUT_PLAN_INPUTS =
  "snapshot carries no plan inputs; the fleet controller predates this gateway image";
const RESTORE_SNAPSHOT_WITHOUT_PERSONA =
  "snapshot carries no persona; the fleet controller predates this gateway image";

type PlanInputSnapshot = Record<string, unknown> & {
  planInputs: Record<string, unknown>;
  contextTemplateKey: string;
};
type RestoreSnapshotRecord = PlanInputSnapshot & { persona: Record<string, unknown> | null };

function carriesPlanInputs(snapshot: Record<string, unknown>): snapshot is PlanInputSnapshot {
  return isRecord(snapshot.planInputs) &&
    typeof snapshot.contextTemplateKey === "string" &&
    snapshot.contextTemplateKey.length > 0;
}

function carriesPersona(snapshot: PlanInputSnapshot): snapshot is RestoreSnapshotRecord {
  return snapshot.persona === null || isRecord(snapshot.persona);
}

function restoreSnapshotRecord(body: RestoreMigrationRequestBody): RestoreSnapshotRecord | string {
  const snapshot: unknown = body.snapshot;
  if (!isRecord(snapshot)) return RESTORE_SNAPSHOT_MISMATCH;
  if (snapshot.uid !== body.uid || snapshot.slug !== body.slug) return RESTORE_SNAPSHOT_MISMATCH;
  if (!carriesPlanInputs(snapshot)) return RESTORE_SNAPSHOT_WITHOUT_PLAN_INPUTS;
  return carriesPersona(snapshot) ? snapshot : RESTORE_SNAPSHOT_WITHOUT_PERSONA;
}

function snapshotFromRestoreBody(body: RestoreMigrationRequestBody): UserSnapshot | string {
  const snapshot = restoreSnapshotRecord(body);
  if (typeof snapshot === "string") return snapshot;
  return {
    uid: snapshot.uid as string,
    slug: snapshot.slug as string,
    contextTemplateKey: snapshot.contextTemplateKey,
    planInputs: snapshot.planInputs,
    gatewayId: snapshot.gatewayId as string,
    status: snapshot.status as UserSnapshot["status"],
    ...(isRecord(snapshot.restoreAuthority) ? { restoreAuthority: snapshot.restoreAuthority as unknown as UserSnapshot["restoreAuthority"] } : {}),
    agentIds: Array.isArray(snapshot.agentIds)
      ? snapshot.agentIds.filter((id): id is string => typeof id === "string")
      : [],
    repoUrl: typeof snapshot.repoUrl === "string" ? snapshot.repoUrl : "",
    mattermostUserId:
      typeof snapshot.mattermostUserId === "string" ? snapshot.mattermostUserId : null,
    channels: Array.isArray(snapshot.channels) ? snapshot.channels as UserSnapshot["channels"] : [],
    ownerName: typeof snapshot.ownerName === "string" ? snapshot.ownerName : body.slug,
    persona: snapshot.persona,
    projects: Array.isArray(snapshot.projects) ? snapshot.projects as UserSnapshot["projects"] : [],
    projectAgents: Array.isArray(snapshot.projectAgents) ? snapshot.projectAgents as UserSnapshot["projectAgents"] : [],
    projectCheckoutScope: restoreProjectCheckoutScope(snapshot.projectCheckoutScope),
    freeTierModelRef:
      typeof snapshot.freeTierModelRef === "string" ? snapshot.freeTierModelRef : undefined,
    builderAgentDefault: isRecord(snapshot.builderAgentDefault)
      ? (snapshot.builderAgentDefault as UserSnapshot["builderAgentDefault"])
      : undefined,
    byotActive: snapshot.byotActive === true,
    systemConfig: isRecord(snapshot.systemConfig)
      ? (snapshot.systemConfig as UserSnapshot["systemConfig"])
      : undefined,
  };
}

function acknowledgedProjectCheckouts(projects: FleetBrokerUserSnapshot["projects"], commits: Record<string, unknown>) {
  const checkouts = new Map([["workspace", ""]]);
  for (const project of projects) {
    if (project.provisioningState !== undefined && project.provisioningState !== "active") continue;
    const repo = project.giteaRepoName;
    if (!repo || !projectCheckoutEnabled(project.checkoutEnabled) || !Object.hasOwn(commits, repo)) continue;
    if (!isValidProjectId(project.projectSlug) || checkouts.has(repo) ||
        (project.repoSource?.provider === "github" && !project.repoSource.workingCopy?.ready)) {
      throw new Error("Workspace restore project has no unique canonical Gitea checkout");
    }
    checkouts.set(repo, path.join("projects", project.projectSlug));
  }
  return checkouts;
}

function acknowledgedWorkspaceCheckouts(body: RestoreMigrationRequestBody): Map<string, string> {
  const commits = body.workspaceCommits;
  if (!isRecord(commits) || !Object.hasOwn(commits, "workspace") || !body.snapshot.repoUrl) {
    throw new Error("Workspace restore requires an acknowledged canonical user workspace");
  }
  const checkouts = acknowledgedProjectCheckouts(body.snapshot.projects, commits);
  for (const [repo, commit] of Object.entries(commits)) {
    if (!checkouts.has(repo) || typeof commit !== "string" || !/^[0-9a-f]{40}$/.test(commit)) {
      throw new Error("Workspace restore contains an unknown repository or invalid commit");
    }
  }
  return checkouts;
}

function requiredRestoreAuthority(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody) {
  const expected = body.snapshot.restoreAuthority;
  if (!expected || expected.uid !== body.uid || expected.slug !== body.slug || expected.gatewayId !== deps.gatewayId ||
      expected.migrationId !== body.migrationId || expected.phase !== "dispatched" ||
      (body.freshRuntimeStores === true && (expected.freshRuntimeStores !== true ||
        expected.expectedSystemConfigCommit !== body.expectedSystemConfigCommit))) {
    throw new Error("Acknowledged workspace restore has no matching dispatched authority");
  }
  return expected;
}

async function verifyRestoredWorkspaceBlobs(
  broker: ReturnType<typeof createFleetBrokerClient>, slug: string,
  { checkout, repo, commit, relativePath }: { checkout: string; repo: string; commit: string; relativePath: string },
) {
  const manifestContents = readAcknowledgedWorkspaceAssetManifest(checkout, repo, commit);
  if (manifestContents === null) return;
  await verifyPinnedWorkspaceBlobs(broker, {
    slug, ...(repo === "workspace" ? {} : { project: path.basename(relativePath) }), manifestContents,
  });
}

async function checkedWorkspaceRestore(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody) {
  const isolated = deps.adapter.isIsolatedGateway?.();
  if (isolated !== false && !(isolated === true && body.freshRuntimeStores === true &&
      deps.adapter.isConfiguredUser?.(body.slug) === true)) {
    throw new Error("Acknowledged workspace restore has no matching target profile");
  }
  const checkouts = acknowledgedWorkspaceCheckouts(body);
  const expected = requiredRestoreAuthority(deps, body);
  const assertCurrent = async () => {
    const fresh = await deps.readHeldSourceSnapshot?.(body.uid);
    if (fresh?.uid !== body.uid || fresh.slug !== body.slug || fresh.gatewayId !== deps.gatewayId ||
        fresh.status !== "complete" || fresh.runtimeMutationFenced !== true ||
        !isDeepStrictEqual(fresh.restoreAuthority, expected)) {
      throw new Error("Acknowledged workspace restore authority changed");
    }
    const observed = acknowledgedWorkspaceCheckouts({ ...body, snapshot: fresh });
    if (!isDeepStrictEqual(observed, checkouts)) throw new Error("Acknowledged workspace restore repository scope changed");
  };
  const assertQuiet = () => {
    if (!hasQuietTargetImportState(deps, body.slug)) throw new Error("Acknowledged workspace restore target is in use");
  };
  const isMounted = deps.getMountedUsers?.().includes(body.slug) === true;
  const assertReplayReady = async () => {
    if (deps.adapter.userMountMarked?.(body.slug) !== true ||
        !(await verifyMigrationResponse(deps, body)).ready ||
        deps.getMountedUsers?.().includes(body.slug) !== true) {
      throw new Error("Acknowledged workspace restore replay has no completed ready mount");
    }
  };
  await assertCurrent();
  if (!isMounted) assertQuiet();
  return {
    isMounted,
    assertCurrent,
    async materialize() {
      if (isMounted) await assertReplayReady();
      const verifyBlobs = body.freshRuntimeStores ? createFleetBrokerClient(deps.gatewayId) : undefined;
      for (const [repo, commit] of Object.entries(body.workspaceCommits!)) {
        await assertCurrent();
        const checkout = path.join(CUSTOMERS_DIR, body.slug, checkouts.get(repo)!);
        if (await fs.realpath(checkout) !== checkout) throw new Error("Acknowledged workspace path is not canonical");
        if (isMounted) {
          if (!acknowledgedWorkspaceCommitIsCurrent(checkout, repo, commit)) {
            throw new Error("Acknowledged workspace restore replay found changed work");
          }
        } else {
          assertQuiet();
          materializeAcknowledgedWorkspaceCommit(checkout, repo, commit);
        }
        if (verifyBlobs) await verifyRestoredWorkspaceBlobs(verifyBlobs, body.slug, { checkout, repo, commit, relativePath: checkouts.get(repo)! });
      }
      await assertCurrent();
      if (isMounted) await assertReplayReady();
      else assertQuiet();
    },
  };
}

type WorkspaceRestore = Awaited<ReturnType<typeof checkedWorkspaceRestore>>;

function replayConfigOmissions(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody) {
  const commit = body.expectedSystemConfigCommit;
  if (!body.freshRuntimeStores || !commit) return undefined;
  if (deps.adapter.isIsolatedGateway?.() === true) return readDurableConfigProjectionOmissions(OPENCLAW_DIR, body.slug, commit);
  return readConfigRestoreOmissions(OPENCLAW_DIR, body.migrationId, body.slug, commit);
}

async function permitIsolatedRestore(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody,
  restoreWorkspace?: WorkspaceRestore, restoredRevision?: string) {
  const targetPodUid = process.env.POD_UID?.trim();
  if (!targetPodUid || !restoreWorkspace || !deps.permitFreshRestoreTarget || !deps.completeFreshBuilderProjection) {
    throw new Error("Fresh isolated restore requires its active reserved process gate");
  }
  await restoreWorkspace.assertCurrent();
  await deps.permitFreshRestoreTarget({ migrationId: body.migrationId, slug: body.slug, targetPodUid }, restoredRevision);
  await restoreWorkspace.assertCurrent();
}

async function completeRestoredBuilderProjection(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody,
  restoreWorkspace: WorkspaceRestore | undefined) {
  if (!body.freshRuntimeStores || !body.expectedSystemConfigCommit || deps.adapter.isIsolatedGateway?.() !== true) return;
  if (!restoreWorkspace || !deps.completeFreshBuilderProjection || deps.adapter.userMountMarked?.(body.slug) !== true) {
    throw new Error("Fresh Builder projection completion requires its restored mount and authority");
  }
  await restoreWorkspace.assertCurrent();
  deps.completeFreshBuilderProjection(body.uid, body.slug, body.expectedSystemConfigCommit);
}

async function replayWorkspaceRestore(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody,
  restoreWorkspace: NonNullable<WorkspaceRestore>): Promise<RestoreMigrationResponse> {
  await completeRestoredBuilderProjection(deps, body, restoreWorkspace);
  if (body.freshRuntimeStores && deps.adapter.isIsolatedGateway?.() === true) {
    await permitIsolatedRestore(deps, body, restoreWorkspace, body.expectedSystemConfigCommit);
  }
  await restoreWorkspace.materialize();
  const configOmissions = replayConfigOmissions(deps, body);
  return { migrationId: body.migrationId, slug: body.slug, restored: true, steps: ["verify-restored-workspace"],
    ...(configOmissions ? { configOmissions } : {}) };
}

function restorationAdapter(
  deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody, snapshot: UserSnapshot, restoreWorkspace: WorkspaceRestore | undefined,
  reportConfigProjection: (omissions: RuntimeConfigRestoreOmission[]) => void,
): UserLifecycleAdapter {
  return {
    ...deps.adapter,
    loadUserSnapshot: async (uid) => {
      const fresh = await deps.adapter.loadUserSnapshot(uid);
      return uid === snapshot.uid ? fresh ?? snapshot : fresh;
    },
    uidForSlug: async (slug) => slug === snapshot.slug ? snapshot.uid : deps.adapter.uidForSlug(slug),
    ...(restoreWorkspace || body.expectedSystemConfigCommit ? {
      applyAddUserConfigPatch: async (owner, update, options) => {
        options?.signal?.throwIfAborted();
        await restoreWorkspace?.materialize();
        options?.signal?.throwIfAborted();
        return deps.adapter.applyAddUserConfigPatch(owner, update, {
          ...options,
          ...(body.expectedSystemConfigCommit ? {
            expectedSystemConfigCommit: body.expectedSystemConfigCommit,
            freshRuntimeStores: body.freshRuntimeStores,
            reportConfigProjection,
          } : {}),
        });
      },
    } : {}),
  };
}

async function performRestore(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody, snapshot: UserSnapshot): Promise<RestoreMigrationResponse> {
  const restoreWorkspace = body.workspaceCommits === undefined ? undefined : await checkedWorkspaceRestore(deps, body);
  if (restoreWorkspace?.isMounted) return replayWorkspaceRestore(deps, body, restoreWorkspace);
  await pauseSystemConfigWatchForUser(deps, body.slug);
  if (body.freshRuntimeStores && deps.adapter.isIsolatedGateway?.() === true) await permitIsolatedRestore(deps, body, restoreWorkspace);
  deps.adapter.markUserMigratingIn?.(body.slug);
  deps.adapter.seedUserSnapshotForMigration?.(body.snapshot);
  let configOmissions: RuntimeConfigRestoreOmission[] | undefined;
  const adapter = restorationAdapter(deps, body, snapshot, restoreWorkspace, omissions => { configOmissions = omissions; });
  const restored = await restoreUserRuntimeFromSnapshot(adapter, snapshot, {
    ...(deps.adapter.isIsolatedGateway?.() === false ? { migrationId: body.migrationId } : {}),
    ...(restoreWorkspace ? { skipWorkspaceTemplateSeeding: true } : {}),
    ...(body.freshRuntimeStores ? { deferRuntimeVerification: true, deferWorkspaceContextReassert: true } : {}),
  });
  if (restored.restored) await completeRestoredBuilderProjection(deps, body, restoreWorkspace);
  recordRestoredConvergence(deps, body.slug, restored);
  return { migrationId: body.migrationId, slug: body.slug, restored: restored.restored, steps: restored.steps,
    ...(configOmissions ? { configOmissions } : {}) };
}

function restoreRequestError(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody, requestPath: string) {
  if (typeof body.uid !== "string" || body.uid.length === 0) return "missing uid";
  if (body.freshRuntimeStores !== undefined && (body.freshRuntimeStores !== true || !body.expectedSystemConfigCommit)) {
    return "invalid_fresh_runtime_store_restore";
  }
  if (body.expectedSystemConfigCommit !== undefined && (
    typeof body.expectedSystemConfigCommit !== "string" || !/^[a-f0-9]{40,64}$/.test(body.expectedSystemConfigCommit) ||
    !body.workspaceCommits || requestPath !== `/resume-restore/${deps.gatewayId}`
  )) return "invalid durable config revision";
  return null;
}

async function verifyFreshRestoredConversation(deps: MigrationHandlerDeps, body: RestoreMigrationRequestBody) {
  const current = await deps.readHeldSourceSnapshot?.(body.uid);
  if (!current?.coachToken || current.uid !== body.uid || current.slug !== body.slug || current.gatewayId !== deps.gatewayId ||
      !current.runtimeMutationFenced || !isDeepStrictEqual(current.restoreAuthority, body.snapshot.restoreAuthority)) {
    throw new Error("Restored conversation verification lost its assigned owner");
  }
  await verifyRestoredConversation(current, createChannelSessionMattermostClient({
    token: current.coachToken, baseUrl: process.env.MM_URL ?? "",
  }));
}

export function createRestoreHandler(deps: MigrationHandlerDeps): RequestHandler {
  const log = deps.log ?? provisionerLog;
  const active = new Map<string, { identity: string; result: Promise<RestoreMigrationResponse> }>();
  return (req, res) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<RestoreMigrationRequestBody>(
      req,
      res,
      deps,
      log,
    );
    if (!body) return;
    const requestError = restoreRequestError(deps, body, req.path);
    if (requestError) {
      res.status(400).json({ error: requestError });
      return;
    }
    const snapshot = snapshotFromRestoreBody(body);
    if (typeof snapshot === "string") {
      log(`[migration-http] 🔴 restore migrationId=${body.migrationId} slug=${body.slug}: ${snapshot}`, { status: "failed" });
      res.status(400).json({ error: snapshot });
      return;
    }

    try {
      if (body.workspaceCommits !== undefined && req.path !== `/resume-restore/${deps.gatewayId}`) {
        throw new Error("Acknowledged workspace restore requires the Shared resume route");
      }
      const identity = JSON.stringify(body);
      let entry = active.get(body.uid);
      if (entry && entry.identity !== identity) throw new Error("user restore is still settling under a different request");
      if (!entry) {
        const result = Promise.resolve().then(() => performRestore(deps, body, snapshot));
        entry = { identity, result };
        active.set(body.uid, entry);
        const owned = entry;
        const release = () => {
          if (active.get(body.uid) === owned) active.delete(body.uid);
        };
        void result.then(release, release);
      }
      const response = await entry.result;
      if (body.freshRuntimeStores) await verifyFreshRestoredConversation(deps, body);
      log(
        `[migration-http] 🟢 restore migrationId=${body.migrationId} slug=${body.slug} steps=${response.steps.join(",")}`,
      );
      res.status(200).json(response);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      log(`[migration-http] 🔴 restore migrationId=${body.migrationId} slug=${body.slug}: ${message}`, { status: "failed" });
      res.status(500).json({ error: "restore failed", message });
    }
  });
}

function validHeldSourceBinding(body: HeldNativeSourceReconcileRequest, gatewayId: string, now: number): boolean {
  const { binding, migrationId, slug, nonce, expiresAt } = body;
  return Boolean(binding && binding.gatewayId === gatewayId && binding.slug === slug &&
    migrationId === `mig-${binding.operationId}` && /^[a-f0-9]{64}$/.test(nonce) &&
    Number.isSafeInteger(expiresAt) && expiresAt >= now && expiresAt <= now + 90_000);
}

async function restoreHeldSourceRuntime(
  deps: MigrationHandlerDeps, body: HeldNativeSourceReconcileRequest, full: FleetBrokerUserSnapshot, assertHeld: () => Promise<void>,
) {
  const { binding, migrationId, slug } = body;
  const snapshot = snapshotFromRestoreBody({ migrationId, uid: binding.uid, slug, snapshot: full });
  if (typeof snapshot === "string") throw new Error("The held source broker snapshot is invalid");
  await pauseSystemConfigWatchForUser(deps, slug);
  await assertHeld();
  deps.adapter.seedUserSnapshotForMigration!(full);
  let settled: Promise<void> | undefined;
  try {
    const restored = await restoreUserRuntimeFromSnapshot(deps.adapter, snapshot, {
      keepSourceQuiescing: true, beforeRuntimePublish: assertHeld, onWorkSettled: value => { settled = value; },
    });
    await assertHeld();
    if (!restored.convergedState || !restored.appliedFingerprint || restored.pendingProjectClones.length) {
      throw new Error("The held source did not converge");
    }
    recordRestoredConvergence(deps, slug, restored);
    return { migrationId, slug, restored: restored.restored, steps: restored.steps };
  } finally {
    await settled;
  }
}

export function createHeldNativeSourceReconcileHandler(deps: MigrationHandlerDeps) {
  const log = deps.log ?? provisionerLog;
  return (req: Request, res: Response) => withLogContext({}, async () => {
    const body = parseAndVerifyJsonBody<HeldNativeSourceReconcileRequest>(req, res, deps, log, heldNativeSourceReconcileJobId);
    if (!body) return;
    const { binding, migrationId, slug } = body;
    const now = (deps.now ?? Date.now)();
    if (!validHeldSourceBinding(body, deps.gatewayId, now)) {
      res.status(400).json({ error: "invalid_held_source_binding" });
      return;
    }
    const { readHeldSourceSnapshot, flushLocalState } = deps;
    const heldSourceKeeper = deps.getHeldSourceKeeper?.();
    const exportManifest = deps.adapter.exportOpenClawActivationManifest;
    if (!heldSourceKeeper || !readHeldSourceSnapshot || !flushLocalState || !exportManifest ||
        !deps.adapter.seedUserSnapshotForMigration || !deps.adapter.recordAppliedFingerprint ||
        deps.adapter.isIsolatedGateway?.() !== true) {
      res.status(409).json({ error: "held_source_maintenance_unavailable" });
      return;
    }
    try {
      const proof = await runHeldSourceReconcile(body, heldSourceKeeper, {
        readSnapshot: readHeldSourceSnapshot,
        restore: (full, assertHeld) => restoreHeldSourceRuntime(deps, body, full, assertHeld),
        drain: async () => {
          const voice = await waitForVoiceDrain(deps, slug, migrationId);
          if (voice.activeCalls) return { drained: false, runningCount: voice.activeCalls };
          return deps.adapter.quiesceUser(slug, 60_000, { stopMattermost: true, schedulerMigrationId: binding.schedulerMigrationId, retainNonportable: true });
        },
        flush: () => flushLocalState({ slug, reason: "native-return" }),
        exportManifest: () => exportManifest.call(deps.adapter, slug),
      });
      res.json({ requestId: binding.requestId, holdGeneration: binding.holdGeneration, nonce: body.nonce, proof });
    } catch (error) {
      log(`[migration-http] held source reconciliation refused for ${slug} (${error instanceof Error ? error.name : "unknown error"})`, { status: "failed" });
      res.status(409).json({ error: "held_source_reconciliation_incomplete" });
    }
  });
}

function recordRestoredConvergence(
  deps: MigrationHandlerDeps,
  slug: string,
  restored: RestoreUserRuntimeResult,
): void {
  if (!deps.adapter.recordAppliedFingerprint) return;
  const log = deps.log ?? provisionerLog;
  if (!restored.convergedState) {
    log(
      `⚠ [migration-http] restore of ${slug} left its re-assert incomplete; no fingerprint recorded so the reconcile re-ensures it`,
    );
    return;
  }
  if (restored.appliedFingerprint === undefined) {
    log(
      `⚠ [migration-http] restore of ${slug} reported no applied fingerprint; the reconcile re-ensures it as content-stale`,
    );
    return;
  }
  deps.adapter.recordAppliedFingerprint(
    slug,
    restored.pendingProjectClones.length > 0
      ? pendingCloneAppliedFingerprint(restored.appliedFingerprint)
      : restored.appliedFingerprint,
  );
}

import { projectAgentWorkspace } from "@octogee/core/project-agent-workspaces";
import { isDeepStrictEqual } from "node:util";
import type { LogContext } from "@octogee/shared/server/service-logger";
import {
  discardCodexStoreSnapshots,
  installCodexStoreSnapshots,
  prepareCodexStoreSnapshots,
} from "../codex-store-snapshot.js";
import * as path from "node:path";
import type { FinishRsyncImportRequestBody, MigrationTransferMode } from "@octogee/shared/types/fleet-controller";
import { parseAgentId, projectAgentId } from "@octogee/shared/types/identity";
import {
  installPreparedAgentStores,
  prepareAgentStoreSnapshots,
  type PreparedAgentStores,
} from "../agent-store-snapshot.js";
import { upgradeImportedAgentStores } from "../openclaw-import-upgrade.js";
import { reattachUserAgents } from "../reattach-user-agents.js";
import { activeAgentProjectIds } from "../openclaw-config-users.js";
import { PROC_ROOT } from "../held-files.js";
import { assertTargetIdentityCustody } from "../migration-activation-manifest.js";
import { openClawConfigPath } from "../openclaw-config-path.js";
import type { MigrationHandlerDeps } from "./shared.js";
import type { RSyncImportSession } from "./import-sessions.js";
import { copyStageToOpenClaw, removeObsoletePreparedProjects } from "./import-staging.js";
import {
  releaseAgentForImport,
  type UserImportTarget,
  type ConfiguredUserActivation,
  assertSystemConfigImportHeld,
  targetIdentityCustody,
} from "./target-activation.js";

interface StagedImportInput {
  preserveSource?: true;
  preserveWorkspaceEntries?: boolean;
  deps: MigrationHandlerDeps;
  session: RSyncImportSession;
  stagedEntries: ReadonlySet<string>;
  slug: string;
  mode: MigrationTransferMode;
  activation: ConfiguredUserActivation | null;
  heldTarget?: UserImportTarget;
  signal: AbortSignal;
  log: (msg: string, fields?: LogContext) => void;
}

async function carriedUserWorkspace(input: StagedImportInput, agentId: string): Promise<string | null> {
  const parsed = parseAgentId(agentId);
  if (parsed.kind === "unknown" || parsed.username !== input.slug) return null;
  const uid = await input.deps.adapter.uidForSlug(input.slug);
  if (!uid) throw new Error("Carried user workspace has no current owner");
  const snapshot = await input.deps.adapter.loadUserSnapshot(uid, { refresh: true });
  if (!snapshot || snapshot.uid !== uid || snapshot.slug !== input.slug) throw new Error("Carried user workspace ownership changed");
  const workspace = path.join(input.session.importDir, "customers", input.slug);
  if (parsed.kind === "coach") return workspace;
  if (!activeAgentProjectIds(snapshot.projectAgents ?? []).has(parsed.project)) return null;
  const privateWorkspace = snapshot.projectAgents?.some(agent => agent.projectId === parsed.project && agent.githubBacked);
  return privateWorkspace ? projectAgentWorkspace(workspace, parsed.project) : path.join(workspace, "projects", parsed.project);
}

async function heldUserImport(input: StagedImportInput): Promise<UserImportTarget | null> {
  if (input.heldTarget) {
    await assertSystemConfigImportHeld(input.deps, input.heldTarget);
    return input.heldTarget;
  }
  const activation = input.activation;
  if (!activation || activation.live) return null;
  return await input.deps.surgeTargetOpenClawHeld?.(activation.request) === true ? activation.request : null;
}

function upgradesCarriedAgents(input: StagedImportInput): boolean {
  return input.deps.adapter.isIsolatedGateway?.() === false || Boolean(input.activation);
}

async function authorizeCarriedAgents(input: StagedImportInput, prepared: PreparedAgentStores) {
  if (!upgradesCarriedAgents(input)) return null;
  const readAuthority = input.deps.adapter.targetMigrationIdentityCustody;
  if (!readAuthority) throw new Error("target requires current migration agent authority");
  const authority = await readAuthority(input.slug, input.session.migrationId);
  const body = { migrationId: input.session.migrationId } as FinishRsyncImportRequestBody;
  assertTargetIdentityCustody(authority.custody, targetIdentityCustody(input.deps, body, authority.custody.uid));
  const expected = authority.anchors;
  if (!Array.isArray(expected) || expected.length !== prepared.stores.length ||
      new Set(expected.map(anchor => anchor.agentId)).size !== expected.length ||
      new Set(prepared.stores.map(store => store.agentId)).size !== prepared.stores.length) {
    const roster = (ids: unknown[]) => `[${ids.map(String).sort().join(", ")}]`;
    const authorized = Array.isArray(expected) ? roster(expected.map(anchor => anchor.agentId)) : "unreadable";
    throw new Error(`carried agent roster does not match migration authority: authority ${authorized} carried ${roster(prepared.stores.map(store => store.agentId))}`);
  }
  const stores = prepared.stores.map(store => {
    const anchor = expected.find(item => item.agentId === store.agentId);
    if (!anchor) throw new Error(`carried agent is not authorized: ${store.agentId}`);
    return { ...anchor, anchorPath: store.destinationPath };
  });
  return { readAuthority, authority, body, stores };
}

async function upgradeCarriedAgents(input: StagedImportInput, authorized: NonNullable<Awaited<ReturnType<typeof authorizeCarriedAgents>>>): Promise<void> {
  const { readAuthority, authority, body, stores } = authorized;
  if (stores.length === 0) return;
  const assertCurrent = async () => {
    input.signal.throwIfAborted();
    if (!isDeepStrictEqual(await readAuthority(input.slug, input.session.migrationId), authority)) {
      throw new Error("target migration agent authority changed");
    }
    assertTargetIdentityCustody(authority.custody, targetIdentityCustody(input.deps, body, authority.custody.uid));
    input.signal.throwIfAborted();
  };
  await (input.deps.upgradeImportedAgents ?? upgradeImportedAgentStores)({ stores, allowUpgrade: !input.preserveSource, assertCurrent, signal: input.signal,
    log: message => input.log(message), run: input.deps.runOpenClaw });
}

async function carriedArchivedProjectAgent(input: StagedImportInput, agentId: string): Promise<boolean> {
  const parsed = parseAgentId(agentId);
  if (parsed.kind !== "project" || parsed.username !== input.slug) return false;
  const uid = await input.deps.adapter.uidForSlug(input.slug);
  if (!uid) throw new Error("Carried user workspace has no current owner");
  const snapshot = await input.deps.adapter.loadUserSnapshot(uid, { refresh: true });
  if (!snapshot || snapshot.uid !== uid || snapshot.slug !== input.slug) throw new Error("Carried user workspace ownership changed");
  return (snapshot.archivedProjectIds ?? []).some(projectId => projectAgentId(input.slug, projectId) === agentId);
}

async function reattachOfflineUserAgents(input: StagedImportInput, prepared: PreparedAgentStores, offlineTarget: UserImportTarget): Promise<void> {
  if (input.heldTarget || prepared.stores.length === 0) return;
  const { deps, session, log } = input;
  const startedAt = Date.now();
  await reattachUserAgents({
    stores: prepared.stores,
    diagnosticIdentity: offlineTarget,
    env: { ...process.env, OPENCLAW_STATE_DIR: session.importDir, OPENCLAW_DIR: session.importDir, OPENCLAW_CONFIG_PATH: openClawConfigPath() },
    run: deps.runOpenClaw,
    resolveCarriedWorkspace: agentId => carriedUserWorkspace(input, agentId),
    retainsUnregistered: agentId => carriedArchivedProjectAgent(input, agentId),
    signal: input.signal,
    log,
    assertHeld: async () => {
      if (await deps.surgeTargetOpenClawHeld?.(offlineTarget) !== true) {
        throw new Error("Native user restoration requires the migration target to remain held");
      }
    },
  });
  log(`[migration-rsync] final-import agent-reattach migrationId=${session.migrationId} slug=${input.slug} agents=${prepared.stores.length}`, { durationMs: Date.now() - startedAt });
}

function liveTargetRosterReader(
  input: StagedImportInput,
  offlineTarget: boolean,
): (() => Promise<ReadonlySet<string>>) | undefined {
  if (offlineTarget || input.heldTarget) return undefined;
  if (input.activation && !input.activation.live) return undefined;
  return input.deps.liveRosterAgentIds;
}

async function installAndUpgradeCarriedAgents(
  input: StagedImportInput,
  prepared: Awaited<ReturnType<typeof prepareAgentStoreSnapshots>>,
  authorized: Awaited<ReturnType<typeof authorizeCarriedAgents>>,
  offlineTarget: Awaited<ReturnType<typeof heldUserImport>>,
  copyFinalFiles: () => Promise<void>,
): Promise<void> {
  const { deps, session, log } = input;
  if (!offlineTarget) await copyFinalFiles();
  const installStartedAt = Date.now();
  const rosteredAgentIds = liveTargetRosterReader(input, Boolean(offlineTarget));
  await installPreparedAgentStores({
    prepared,
    releaseAgent: (agentId) => releaseAgentForImport(deps, input, agentId, log),
    ...(rosteredAgentIds ? { rosteredAgentIds } : {}),
    procRoot: deps.procRoot ?? PROC_ROOT,
    log,
  });
  log(`[migration-rsync] final-import agent-install migrationId=${session.migrationId} slug=${input.slug}`, { durationMs: Date.now() - installStartedAt });
  if (authorized) {
    const upgradeStartedAt = Date.now();
    await upgradeCarriedAgents(input, authorized);
    if (prepared.stores.length > 0) {
      log(`[migration-rsync] final-import agent-upgrade migrationId=${session.migrationId} slug=${input.slug}`, { durationMs: Date.now() - upgradeStartedAt });
    }
  }
  if (offlineTarget) {
    await reattachOfflineUserAgents(input, prepared, offlineTarget);
    await copyFinalFiles();
  }
}

export async function deliverStagedImport(input: StagedImportInput) {
  const { deps, session, log } = input;
  if (input.preserveSource && input.activation && !input.activation.live) {
    throw new Error("Isolated target did not finish normal startup before import; source retained");
  }
  const deferAgentState = input.mode === "pre" && (!input.activation || input.activation.live);
  const copyOptions = {
    mode: input.mode,
    baselineEntries: session.baselineEntries,
    deferAgentState,
    stagedEntries: input.stagedEntries,
    ...(input.preserveWorkspaceEntries ? { preserveWorkspaceEntries: true } : {}),
  };
  if (input.mode !== "final") {
    if (input.activation) await removeObsoletePreparedProjects(deps, session, input.slug);
    await copyStageToOpenClaw(session.stageDir, session.importDir, input.slug, copyOptions);
    return;
  }
  const snapshotStartedAt = Date.now();
  const prepared = await prepareAgentStoreSnapshots({
    stageDir: session.stageDir,
    importDir: session.importDir,
    migrationId: session.migrationId,
    signal: input.signal,
    log,
  });
  log(`[migration-rsync] final-import agent-snapshots migrationId=${session.migrationId} slug=${input.slug}`, { durationMs: Date.now() - snapshotStartedAt });
  if (input.activation && !input.preserveWorkspaceEntries) await removeObsoletePreparedProjects(deps, session, input.slug);
  const codex = await prepareCodexStoreSnapshots(session.stageDir, log);
  const copyFinalFiles = async () => {
    const copyStartedAt = Date.now();
    await copyStageToOpenClaw(session.stageDir, session.importDir, input.slug, copyOptions);
    log(`[migration-rsync] final-import file-copy migrationId=${session.migrationId} slug=${input.slug}`, { durationMs: Date.now() - copyStartedAt });
  };
  try {
    const authorized = await authorizeCarriedAgents(input, prepared);
    const offlineTarget = await heldUserImport(input);
    await installAndUpgradeCarriedAgents(input, prepared, authorized, offlineTarget, copyFinalFiles);
    await installCodexStoreSnapshots({ prepared: codex, importDir: session.importDir, procRoot: deps.procRoot ?? PROC_ROOT, log, signal: input.signal });
    return authorized?.authority;
  } finally {
    await discardCodexStoreSnapshots(codex, log);
  }
}

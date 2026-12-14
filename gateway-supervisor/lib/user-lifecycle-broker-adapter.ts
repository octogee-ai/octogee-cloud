import { portableAgentPreferenceConfig } from "@octogee/shared/types/agent-import";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { isGithubProjectCheckpoint } from "@octogee/core/workspace/workspace-git";
import { initializeRelocatedProjectAgent, projectAgentWorkspace, restoreProjectAgentWorkspaces } from "@octogee/core/project-agent-workspaces";
import { enableSystemConfigWatch } from "./system-config-watch-state.js";
import { readAcceptedUserConfig, readDurableConfigForProjection, readDurableSystemConfigHeadForSlug, recordDurableConfigProjection, hasDurableConfigProjection, hasSharedDurableConfigRestore, recordConfigRestoreOmissions } from "./system-config.js";
import { projectDurableConfig, projectedPreferencePatch, preserveEffectiveAgentPreferences, validatePrivateConfigCandidate } from "./durable-config-projection.js";
import { parseAgentId, projectAgentId } from "@octogee/shared/types/identity";
import { cloneMissingProjects, prepareUserRuntimePublication } from "./user-lifecycle.js";
import { prepareFreshRuntimeUserAgentAnchors, recordReleasedSharedRuntimeTenant } from "./fresh-runtime-stores.js";
import { prepareSharedUserAgentAnchors } from "./agent-anchor-record.js";
import { readProjectRestoreReady, writeProjectRestoreReady } from "@octogee/core/project-asset-state";
import { prepareUserProjectAssets } from "./user-project-assets.js";
import { createBrokeredProjectBlobHydrator } from "./project-blob-materialization.js";
import { sharedMigrationAgentIds, sharedMigrationExportPaths } from "./source-transfer-plan.js";
import { migrateUserScheduler, setUserChannelsRunning } from "./user-channel-quiesce.js";
import { quiesceUserSessionsBounded, sessionStoreForPath } from "./user-session-quiesce.js";
import { userFileStatePaths, removeDepartedUserFileState } from "./user-file-state.js";
import { latestEnsureFailure } from "./reconcile-loop.js";
import { openClawRuntimeUpdateGuard } from "./openclaw-runtime-update-guard.js";
import {
  userOwnerCommandsPatch,
  configuredUserManagedProjectIds,
  configuredUserProjectAgentPatch,
  configuredUserWorkspacePatch,
  validOwnerMmUserId,
} from "./configured-user-project-agents.js";
import { coachMentionPatch, mountedCoachAccount } from "./coach-mention-policy.js";
import { projectAgentsRuntimeReady, reportProjectAgentReadiness } from "./project-agent-readiness.js";
import * as fs from "node:fs";
import * as fsp from "node:fs/promises";
import * as path from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { isDeepStrictEqual } from "node:util";

import type {
  FleetBrokerAgentAnchor,
  FleetBrokerProjectCheckoutScope,
  FleetBrokerProjectRestore,
  FleetBrokerAssignmentRosterEntry,
  FleetBrokerUserSnapshot,
} from "@octogee/shared/types/fleet-broker";
import {
  DEFAULT_USER_AGENT_MODEL_REF,
  DEFAULT_HOUSE_MODEL_REF,
  parseUserAgentModelDefault,
  type UserAgentModelDefault,
} from "@octogee/shared/types/platform-config";
import {
  USER_IMPORT_STARTUP_TIMEOUT_MS,
  CONFIG_PATCH_DEADLINE_MS,
  MIGRATING_IN_PIN_TTL_MS,
} from "@octogee/shared/types/fleet-controller";
import {
  MIGRATION_QUIESCE_GRACE_MS,
  MIGRATION_QUIESCE_STOP_RECHECK_MS,
} from "@octogee/shared/types/workspace-migration";
import { agentIdBelongsToSlug, catalogEntryForModelRef } from "@octogee/shared/types/agent-models";
import { projectCheckoutEnabled, projectRepoSourceFromDoc } from "@octogee/shared/types/project";
import { mattermostAccountEndpointsForTarget } from "@octogee/shared/types/openclaw-mattermost-accounts";
import {
  applyConfigPatch,
  userAgentRosterPatch,
  userConfigAgentRosterReplacePaths,
  userConfigReplacePaths,
  mergeUserBindings,
  orderIsolatedGatewayRoster,
  preserveMountedAgentModels,
  replaceUserAgentsInFullAgentList,
  staleProjectAgentAccountNulls,
  mergePatchValueAlreadyApplied,
  type ConfigCache,
} from "./apply-config-patch.js";
import {
  userAgentIdsInRoster,
  deleteRosterAgents,
} from "./agent-roster-deletion.js";
import {
  createRosterAgents,
  rosterAgentSpecsFromEntries,
} from "./agent-roster-creation.js";
import {
  type GivenUpUserGitKey,
  type UserContext,
  type UserLifecycleAdapter,
  type UserStateImportMode,
  type MmUpdate,
  type ProjectCloneOptions,
  type ProjectCloneTarget,
  type RemoveUserResult,
  type ServiceProvisioningAdapter,
  type UserSnapshot,
} from "./user-lifecycle.js";

import {
  dlog,
  logLevel,
  AGENTS_DIR,
  CUSTOMER_KEYS_DIR,
  CUSTOMERS_DIR,
  OPENCLAW_CONFIG,
  OPENCLAW_DIR,
  readOpenClawConfig,
} from "./config.js";
import type { FleetBrokerClient } from "./fleet-broker-client.js";
import {
  userDefaultAgentId,
  resolveOpenClawStateDir,
} from "./fleet-http-migration/index.js";
import {
  OpenclawWireError,
  isAgentDeletionDrainingRpcError,
  provisionDefaultAgentAutomation,
  type ConfigGetResult,
  type DegradedSecretOwner,
  type GatewayRpcClient,
} from "./gateway-rpc.js";
import { CREW_IDENTITY } from "@octogee/core/crew";
import { readPostgresAgentAnchor } from "@octogee/core/agent-postgres";
import {
  cloneProjectRepo,
  cloneWorkspaceRepo,
  userRepositoryHasCanonicalRemote,
  generateUserSshKey,
  initWorkspaceRepo,
  projectCheckoutMatchesSource,
  readLocalUserPubKey,
  removePartialWorkspace,
  setRepoSshCommand,
} from "./git.js";
import { brokeredGitHost } from "./gitea-admin-broker-client.js";
import {
  hasMountedMarker,
  clearMountedMarker,
  clearMigratingInPin,
  assertConfiguredUserPortableStatePlanOnDisk,
  configuredUserPortableStatePlan,
  isMigratingInPinned,
  userDefaultAgentWiredInOpenclawConfig,
  listLocalDefaultAgentWiredSlugs,
  listLocalUserDirs,
  listMigratingInSlugs,
  writeMigratingInPin,
  writeMountedMarker,
} from "./local-default-agent-wired.js";
import {
  SAFE_DEFAULT_AGENT_ID,
  activeAgentProjectIds,
  buildSafeDefaultAgent,
  buildUserAgent,
  buildUserBindings,
  buildMattermostAccounts,
  buildProjectAgentAccounts,
  buildProjectAgents,
  gatewayAgentRoster,
  isSafeDefaultAgentPortableStatePath,
  mattermostAccountBindingsNeedingActivation,
  platformOpenAiEmbeddingMemorySearch,
  platformOpenAiEmbeddingsEnabled,
  rebindPlatformEmbeddingRefs,
  resolveDefaultAgentIdentity,
} from "./openclaw-config-users.js";
import { runOpenClaw, type OpenClawCommandResult } from "./openclaw-cli.js";
import { createSurgeOpenClawProcessSupervisorClient, type SurgeOpenClawProcessGateState } from "@octogee/shared/server/surge-openclaw-process";
import { uninitializedUserState } from "./uninitialized-user-state.js";
import {
  PLATFORM_MODEL_POLICY_ALLOW_PATH,
  userMountConfigPatch,
  userSecurityProjectionReplacePaths,
  platformModelAllowlistPatch,
  restoreModelCredentialOauthStoreForSlug,
  syncModelCredentialsForUser,
} from "./model-credential-sync-runtime.js";
import { MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS } from "./model-credential-materializer.js";
import {
  byosDefaultAgentConfigPatch,
  convergedDefaultAgentToolsValue,
  isPlatformProviderRef,
  platformDefaultAgentModelInputForUser,
  platformProjectAgentModelForUser,
} from "./byot-sync.js";
import {
  materializeBrokerProfilesForAgents,
  openAiCatalogInputForBaseUrl,
  vertexCatalogInputForBaseUrl,
  metaCatalogInputForBaseUrl,
  openRouterCatalogInputForBaseUrl,
} from "./agent-model-token-materializer.js";
import { blobSyncForSlug } from "./blob-sync.js";
import { createBrokeredBlobStore } from "./blob-sync-broker.js";
import {
  activationManifestAgentIds,
  applyOpenClawActivationManifest,
  MIGRATION_ACTIVATION_DIR,
  readActivationManifest,
  removeActivationManifest,
  assertSourceIdentityCustody,
  restoreSourceWorkspaceIdentities,
  captureSourceWorkspaceIdentities,
  captureTargetWorkspaceIdentities,
  privateProjectWorkspaceAgentIds,
  restoreTargetWorkspaceIdentities,
  assertTargetIdentityCustody,
  writeActivationManifest,
  type MigrationTargetIdentityCustody,
  type TargetWorkspaceIdentities,
  type MigrationActivationManifest,
  type MigrationSourceIdentityCustody,
} from "./migration-activation-manifest.js";
import { assertNotHeld, type HeldPathOptions, matchUnder, PROC_ROOT } from "./held-files.js";
import {
  exportActivationManifestWithSecret,
  materializeActivationManifestSecret,
} from "./migration-activation-secrets.js";
import {
  configSecretMaterialChangeReasons,
  createSecretMaterialLedger,
  type SecretMaterialLedger,
} from "./secret-material-change.js";
import { isConfiguredGatewayUser } from "./system-config-watch-state.js";
import { userAgentRuntimePresent } from "./user-agent-runtime.js";
import { writeTierTemplateFiles } from "./tier-template-files.js";
import { reassertConvergedContextFilesForSlug } from "./context-file-convergence.js";
import {
  mattermostProjectAccountSecretChange,
  updateMattermostAccountSecrets,
} from "./mattermost-account-secrets.js";
import { mattermostAccountReady, type MattermostAccountStatus } from "./mattermost-account-status.js";
import { quarantineMalformedDefaultAgentMattermostAccount } from "./mattermost-default-agent-quarantine.js";
import {
  activateMattermostRoutingAfterConfigPatch,
  activatePendingMattermostRouting,
  captureMattermostRoutingActivationBaseline,
  discardMattermostRoutingActivationForUsers,
  markMattermostRoutingActivationPending,
  mattermostRoutingActivationPending,
  stopStaleMattermostRoutingAccounts,
} from "./mattermost-routing-activation.js";
import { snapshotConfigFingerprint } from "./snapshot-fingerprint.js";
import { loadAppliedFingerprints } from "./applied-fingerprint-store.js";
import { userClaimOverlaySlug, userClaimSlug } from "@octogee/shared/server/user-claim";
import { isIsolatedGatewayClassValue } from "@octogee/shared/types/glm";

const WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE: FleetBrokerProjectCheckoutScope = "workspace-only";

const DEFAULT_AGENT = {
  name: CREW_IDENTITY.coach.name,
  emoji: CREW_IDENTITY.coach.emoji,
  model: DEFAULT_USER_AGENT_MODEL_REF,
};

type AddUserConfigPatchOptions = Parameters<
  UserLifecycleAdapter["applyAddUserConfigPatch"]
>[2];

function evictionSlugsExcept(
  mountedSlug: string,
  batch: readonly string[] | undefined,
): string[] {
  return [...new Set(batch ?? [])].filter((slug) => slug !== mountedSlug);
}

async function stillEvictedSlugs(
  mountedSlug: string,
  admitted: readonly string[],
  readCurrent: (() => Promise<readonly string[]>) | undefined,
): Promise<string[]> {
  const batch = readCurrent ? (await readCurrent()).filter((slug) => admitted.includes(slug)) : admitted;
  return evictionSlugsExcept(mountedSlug, batch);
}

function brokerProjectAgents(
  brokerSnapshot: FleetBrokerUserSnapshot,
  withoutProjectIds?: readonly string[],
): NonNullable<UserSnapshot["projectAgents"]> {
  const agents = brokerSnapshot.projectAgents ?? [];
  if (!withoutProjectIds?.length) return agents;
  const excluded = new Set(withoutProjectIds);
  return agents.filter((p) => !excluded.has(p.projectId));
}

async function mattermostAccountsMatchMount(ctx: BrokerCtx, uid: string, slug: string): Promise<boolean> {
  const snapshot = await snapshotForUid(ctx, uid);
  if (!snapshot || snapshot.uid !== uid || snapshot.slug !== slug) throw new Error(`User snapshot unavailable for ${slug}`);
  const owner = snapshot.customerMmUserId;
  if (typeof owner !== "string" || !/^[a-z0-9]{26}$/u.test(owner) || !snapshot.coachToken) return false;
  const projectAgents = brokerProjectAgents(snapshot);
  const accountId = `${slug}-coach`;
  const accountEntry = buildMattermostAccounts([{
    uid, slug, customerMmUserId: owner, channels: snapshot.channels, agentProjects: activeAgentProjectIds(projectAgents),
  }], new Map([[uid, snapshot.coachToken]]))[accountId];
  if (!accountEntry) return false;
  const current = (await ctx.rpc.configGet()).config;
  const patch = brokerUserMountAccountsPatch(current, {
    slug, evictionSlugs: [], brokerSnapshot: snapshot, accountId, accountEntry,
    projectAccounts: buildProjectAgentAccounts(slug, projectAgents, owner), normalizeAccountEndpoints: !ctx.isIsolatedGateway(),
  });
  const withoutTokens = Object.fromEntries(Object.entries(patch).map(([id, account]) => {
    if (!account || typeof account !== "object") return [id, account];
    const { botToken: _botToken, ...fields } = account as Record<string, unknown>;
    return [id, fields];
  }));
  const accounts = (current as { channels?: { mattermost?: { accounts?: Record<string, unknown> } } }).channels?.mattermost?.accounts ?? {};
  const differences = mattermostAccountMountDifferences(accounts, withoutTokens);
  if (differences.length > 0) ctx.log(`[reconcile] ${slug}: Mattermost accounts differ from the mount at ${differences.join(", ")}`);
  return differences.length === 0;
}

function mattermostAccountMountDifferences(accounts: Record<string, unknown>, patch: Record<string, unknown>): string[] {
  return Object.entries(patch).flatMap(([id, want]) => {
    const present = Object.prototype.hasOwnProperty.call(accounts, id);
    if ((want === null) === present) return [id];
    if (!want || typeof want !== "object") return [];
    const have = (accounts[id] ?? {}) as Record<string, unknown>;
    return Object.entries(want)
      .filter(([field, value]) => !mergePatchValueAlreadyApplied(have, { [field]: value }))
      .map(([field]) => `${id}.${field}`);
  }).sort();
}

function brokerUserMattermostUserId(
  brokerSnapshot: FleetBrokerUserSnapshot | null,
  snapshot: UserSnapshot,
): string | null | undefined {
  return brokerSnapshot ? brokerSnapshot.customerMmUserId : snapshot.mattermostUserId;
}

interface BuildBrokeredLifecycleAdapterOptions {
  client: FleetBrokerClient;
  rpc: GatewayRpcClient;
  log: (msg: string, fields?: { status: "failed" }) => void;
  isIsolatedGateway?: () => boolean;
  projectCheckoutScope?: (slug: string) => FleetBrokerProjectCheckoutScope;
  procRoot?: string;
}

interface BrokerCtx {
  client: FleetBrokerClient;
  rpc: GatewayRpcClient;
  log: (msg: string, fields?: { status: "failed" }) => void;
  isIsolatedGateway: () => boolean;
  configCache: ConfigCache;
  snapshotsByUid: Map<string, FleetBrokerUserSnapshot>;
  snapshotsBySlug: Map<string, FleetBrokerUserSnapshot>;
  projectCheckoutScope?: (slug: string) => FleetBrokerProjectCheckoutScope;
  configRemovedForEviction: Set<string>;
  confirmedActiveRosterAgents: Set<string>;
  pendingRuntimeSecrets: Map<string, SecretMaterialLedger>;
  procRoot: string;
}

async function exportSourceActivationManifest(ctx: BrokerCtx, slug: string,
  options: { signal?: AbortSignal; timeoutMs?: number; convergeSource?: boolean } = {}): Promise<MigrationActivationManifest> {
  const startedAt = Date.now();
  const deadline = startedAt + (options.timeoutMs ?? 60_000);
  let waiting = false;
  while (true) {
    options.signal?.throwIfAborted();
    const failure = latestEnsureFailure(slug);
    if (waiting && failure && failure.at >= startedAt && failure.consecutive >= 2) throw new Error(`Source runtime configuration cannot converge for ${slug}: ${failure.message}`);
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      const lastFailure = failure && failure.at >= startedAt ? ": " + failure.message : "";
      throw new Error(`Timed out waiting for source runtime configuration to converge for ${slug}${lastFailure}`);
    }
    const manifest = await openClawRuntimeUpdateGuard.run(async () => {
      if (options.convergeSource && !ctx.isIsolatedGateway()) {
        const uid = await ctx.client.uidForSlug(slug);
        const snapshot = uid ? await ctx.client.userSnapshot(uid) : null;
        if (!snapshot || snapshot.uid !== uid || snapshot.slug !== slug || snapshot.runtimeMutationFenced !== false) {
          throw new Error(`Source runtime convergence requires unfenced serving custody for ${slug}`);
        }
        const applied = loadAppliedFingerprints(path.join(OPENCLAW_DIR, "applied-fingerprints.json")).get(slug);
        if (applied !== snapshotConfigFingerprint(cacheSnapshot(ctx, snapshot))) return null;
      }
      options.signal?.throwIfAborted();
      return exportActivationManifestWithSecret(OPENCLAW_CONFIG, OPENCLAW_DIR, slug);
    }, { signal: options.signal, timeoutMs: remaining, slug, label: `export-manifest:${slug}`, priority: "migration" });
    if (manifest) return manifest;
    if (!waiting) ctx.log(`[migration-activation:${slug}] waiting for source runtime configuration to converge`);
    waiting = true;
    await delay(Math.min(500, Math.max(0, deadline - Date.now())), undefined, { signal: options.signal });
  }
}

// The roster and the departing agents' bindings are `agents.delete`'s job —
// 2026.7.2 rejects any config write that drops roster entries without the
// allowance only that RPC carries. What is left for the patch is the Mattermost
// accounts openclaw's agent deletion does not touch.
function buildRemoveUserAccountsPatch(
  current: unknown,
  slugs: readonly string[],
): { channels: { mattermost: { accounts: Record<string, null> } } } {
  const currentAccounts =
    (current as { channels?: { mattermost?: { accounts?: Record<string, unknown> } } })
      ?.channels?.mattermost?.accounts ?? {};
  const accounts: Record<string, null> = {};
  for (const slug of slugs) {
    accounts[`${slug}-coach`] = null;
    for (const accountId of Object.keys(currentAccounts)) {
      if (accountId.startsWith(`${slug}-proj-`)) accounts[accountId] = null;
    }
  }
  return { channels: { mattermost: { accounts } } };
}

async function freshRosterConfig(ctx: BrokerCtx): Promise<unknown> {
  const fetched = await ctx.rpc.configGet();
  ctx.configCache.current = fetched.config;
  ctx.configCache.hash = fetched.hash;
  return fetched.config;
}

function invalidateConfigCache(ctx: BrokerCtx): void {
  ctx.configCache.current = undefined;
  ctx.configCache.hash = "";
}

function postgresAgentStoreConfigured(): boolean {
  const database = fs.existsSync(OPENCLAW_CONFIG)
    ? (readOpenClawConfig() as { database?: { engine?: string; families?: { agent?: { engine?: string } } } }).database : undefined;
  return (database?.families?.agent?.engine ?? database?.engine) === "postgres";
}

async function prepareUserSharedAnchors(ctx: BrokerCtx, input: {
  uid?: string; slug: string; agentIds: readonly string[]; allowQuiescingExisting?: boolean; migrationId?: string;
  sharedTargetWorkspace?: MigrationActivationManifest["targetWorkspaceIdentities"] | null;
  sourceResume?: MigrationSourceIdentityCustody;
  archivedAgentIds?: ReadonlySet<string>;
}) {
  if (ctx.isIsolatedGateway() || !postgresAgentStoreConfigured()) return undefined;
  const uid = input.uid ?? await ctx.client.uidForSlug(input.slug);
  if (!uid && !input.migrationId) throw new Error(`Shared imported agent anchors require an assigned owner for ${input.slug}`);
  const surgeTarget = !input.allowQuiescingExisting && process.env.GATEWAY_ID &&
    input.migrationId?.startsWith(`surge-${process.env.GATEWAY_ID}-`);
  const migrationBound = !uid || surgeTarget || input.sharedTargetWorkspace !== undefined;
  return prepareSharedUserAgentAnchors({
    ...input, uid: uid ?? undefined, migrationId: migrationBound ? input.migrationId : undefined,
    ...(input.archivedAgentIds ? { archived: { agentIds: input.archivedAgentIds, log: ctx.log } } : {}),
    stateDir: resolveOpenClawStateDir(), broker: ctx.client,
  });
}

async function removeRetiredAgentState(ctx: BrokerCtx, agentId: string, logPrefix: string): Promise<void> {
  const agentDir = path.join(resolveOpenClawStateDir(), "agents", agentId);
  try {
    await assertNotHeld(matchUnder(agentDir), ctx.procRoot);
    await fsp.rm(agentDir, { recursive: true, force: true });
    ctx.log(`${logPrefix} removed retired agent state agentId=${agentId}`);
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    ctx.log(`🔴 ${logPrefix} kept retired agent state agentId=${agentId} path=${agentDir}: ${message}`, { status: "failed" });
  }
}

function archivedProjectAgentIds(snapshot: Pick<FleetBrokerUserSnapshot, "slug" | "archivedProjectIds">): ReadonlySet<string> {
  return new Set((snapshot.archivedProjectIds ?? []).map(projectId => projectAgentId(snapshot.slug, projectId)));
}

async function releaseAgentsAndInvalidateCache(
  ctx: BrokerCtx,
  agentIds: readonly string[],
  logPrefix: string,
  options: { purgeStore?: boolean; archivedAgentIds?: ReadonlySet<string> } = {},
): Promise<void> {
  if (agentIds.length === 0) return;
  const postgres = postgresAgentStoreConfigured();
  const failures: unknown[] = [];
  try {
    for (const agentId of agentIds) {
      try {
        const file = path.join(resolveOpenClawStateDir(), "agents", agentId, "agent", "openclaw-agent.sqlite");
        const archived = options.archivedAgentIds?.has(agentId) === true;
        const purge = options.purgeStore === true && !archived;
        await deleteRosterAgents([agentId], {
          rpc: ctx.rpc, log: ctx.log, logPrefix,
          preserveStore: archived || (!purge && (postgres || readPostgresAgentAnchor(file) !== null)),
        });
        if (purge) await removeRetiredAgentState(ctx, agentId, logPrefix);
        else if (archived) ctx.log(`${logPrefix} kept archived project agent store agentId=${agentId}`);
      } catch (error) { failures.push(error); }
    }
    if (failures.length) throw new AggregateError(failures, failures.map(error => error instanceof Error ? error.message : String(error)).join("; "));
  } finally {
    for (const agentId of agentIds) ctx.confirmedActiveRosterAgents.delete(agentId);
    // Each delete rewrites the roster and prunes bindings, so any cached
    // snapshot — and its base hash — is stale the moment the first one lands.
    invalidateConfigCache(ctx);
  }
}

const DETACH_DRAIN_RETRY_ATTEMPTS = 4;
const DETACH_DRAIN_RETRY_DELAY_MS = 1_000;

async function detachBatchWithDrainRetry(
  ctx: BrokerCtx,
  slug: string,
  batch: readonly string[],
  assertCurrent: () => void | Promise<void>,
): Promise<void> {
  for (let attempt = 1; ; attempt++) {
    try {
      await ctx.rpc.agentsDetachMany({ agentIds: batch });
      return;
    } catch (err) {
      if (!isAgentDeletionDrainingRpcError(err) || attempt >= DETACH_DRAIN_RETRY_ATTEMPTS) throw err;
      ctx.log(`[release:${slug}] agents.detachMany still draining (attempt ${attempt}/${DETACH_DRAIN_RETRY_ATTEMPTS}); retrying in ${DETACH_DRAIN_RETRY_DELAY_MS}ms`);
      await delay(DETACH_DRAIN_RETRY_DELAY_MS);
      await assertCurrent();
    }
  }
}

async function detachAgentsInBatches(ctx: BrokerCtx, slug: string, agentIds: readonly string[], assertCurrent: () => void | Promise<void>): Promise<void> {
  try {
    const batchSize = 5;
    for (let index = 0; index < agentIds.length; index += batchSize) {
      await assertCurrent();
      const batch = agentIds.slice(index, index + batchSize);
      const start = Date.now();
      ctx.log(`[release:${slug}] agents.detachMany started agentCount=${batch.length}`);
      await detachBatchWithDrainRetry(ctx, slug, batch, assertCurrent);
      ctx.log(`[release:${slug}] agents.detachMany completed agentCount=${batch.length} elapsedMs=${Date.now() - start}`);
    }
  } finally {
    for (const agentId of agentIds) ctx.confirmedActiveRosterAgents.delete(agentId);
    invalidateConfigCache(ctx);
  }
}

async function detachBuilderSourceAgents(ctx: BrokerCtx, slug: string, agentIds: readonly string[], signal: AbortSignal): Promise<void> {
  if (agentIds.some(agentId => !agentIdBelongsToSlug(agentId, slug))) {
    throw new Error("Builder source roster contains a foreign agent");
  }
  signal.throwIfAborted();
  const requested = new Set(agentIds);
  const configured = new Set(agentIdsFromConfig(await freshRosterConfig(ctx)));
  const projects = [...requested].filter(agentId => configured.has(agentId) && parseAgentId(agentId).kind === "project");
  if (projects.length === configured.size) projects.pop();
  const batched = projects.length > 1 ? projects : [];
  await detachAgentsInBatches(ctx, slug, batched, () => signal.throwIfAborted());
  const batchedIds = new Set(batched);
  for (const agentId of requested) {
    signal.throwIfAborted();
    if (!batchedIds.has(agentId)) await releaseAgentsAndInvalidateCache(ctx, [agentId], `[release:${agentId}]`);
  }
}

function agentStateRelease(ctx: BrokerCtx, logPrefix: string): AgentStateRelease {
  return {
    releaseAgents: (agentIds) => releaseAgentsAndInvalidateCache(ctx, agentIds, logPrefix),
    procRoot: ctx.procRoot,
  };
}

async function deleteDepartingUserAgents(
  ctx: BrokerCtx,
  slugs: readonly string[],
  logPrefix: string,
): Promise<void> {
  if (slugs.length === 0) return;
  const current = await freshRosterConfig(ctx);
  await releaseAgentsAndInvalidateCache(
    ctx,
    slugs.flatMap((slug) => userAgentIdsInRoster(current, slug)),
    logPrefix,
  );
}

async function deleteSupersededUserAgents(
  ctx: BrokerCtx,
  input: {
    slug: string;
    evictionSlugs: readonly string[];
    keepAgentIds: readonly string[];
    archivedAgentIds?: ReadonlySet<string>;
    logPrefix: string;
    purpose: "reconcile" | "import";
  },
): Promise<unknown> {
  const current = await freshRosterConfig(ctx);
  const keep = new Set(input.keepAgentIds);
  await releaseAgentsAndInvalidateCache(
    ctx,
    input.evictionSlugs.flatMap((slug) => userAgentIdsInRoster(current, slug)),
    input.logPrefix,
  );
  await releaseAgentsAndInvalidateCache(
    ctx,
    userAgentIdsInRoster(current, input.slug).filter((agentId) => !keep.has(agentId)),
    input.logPrefix,
    { purgeStore: input.purpose === "reconcile", archivedAgentIds: input.archivedAgentIds },
  );
  return current;
}

function clearConfirmedRosterAgentsForSlug(ctx: BrokerCtx, slug: string): void {
  for (const agentId of ctx.confirmedActiveRosterAgents) {
    if (agentIdBelongsToSlug(agentId, slug)) ctx.confirmedActiveRosterAgents.delete(agentId);
  }
}

async function ensureUserRosterAgents(
  ctx: BrokerCtx,
  agentEntries: readonly unknown[],
  logPrefix: string,
  opts: { signal?: AbortSignal; waitForAppliedRevision?: boolean; knownRosterConfig?: unknown } = {},
): Promise<void> {
  const specs = rosterAgentSpecsFromEntries(agentEntries);
  if (specs.length === 0) return;
  await Promise.all(specs.map((spec) => fsp.mkdir(spec.workspace, { recursive: true })));
  let pendingSpecs = specs;
  if (specs.some((spec) => ctx.confirmedActiveRosterAgents.has(spec.agentId))) {
    const configured = new Set(agentIdsFromConfig(
      opts.knownRosterConfig !== undefined ? opts.knownRosterConfig : await freshRosterConfig(ctx),
    ));
    for (const spec of specs) {
      if (!configured.has(spec.agentId)) ctx.confirmedActiveRosterAgents.delete(spec.agentId);
    }
    pendingSpecs = specs.filter((spec) => !ctx.confirmedActiveRosterAgents.has(spec.agentId));
    if (pendingSpecs.length === 0) return;
  }
  try {
    for (const spec of pendingSpecs) {
      throwIfConfigApplicationWaitAborted(opts.signal);
      const [created] = await createRosterAgents([spec], { rpc: ctx.rpc, log: ctx.log, logPrefix });
      ctx.confirmedActiveRosterAgents.add(spec.agentId);
      if (created.status === "created" && opts.waitForAppliedRevision !== false) {
        await waitForAppliedConfigRevision(ctx.rpc, spec.agentId, {
          timeoutMs: 60_000,
          logPrefix,
          signal: opts.signal,
          acceptSupersedingRevision: true,
        });
      }
    }
  } finally {
    invalidateConfigCache(ctx);
  }
}

async function reconcileUserRosterAgents(
  ctx: BrokerCtx,
  slug: string,
  evictionSlugs: readonly string[],
  keepAgentIds: readonly string[],
  input: { agentEntries: readonly unknown[]; assignedIdentity?: AssignedWorkspaceIdentityReplay; archivedAgentIds: ReadonlySet<string> },
): Promise<void> {
  await input.assignedIdentity?.detachRetired?.();
  const logPrefix = `[add:${slug}]`;
  const current = await deleteSupersededUserAgents(ctx, {
    slug,
    evictionSlugs,
    keepAgentIds,
    archivedAgentIds: input.archivedAgentIds,
    logPrefix,
    purpose: "reconcile",
  });
  await ensureUserRosterAgents(ctx, input.agentEntries, logPrefix, { knownRosterConfig: current });
}

function cacheSnapshot(ctx: BrokerCtx, snapshot: FleetBrokerUserSnapshot): FleetBrokerUserSnapshot {
  const runtimeScope = ctx.projectCheckoutScope?.(snapshot.slug)
    ?? WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE;
  const projectCheckoutScope =
    runtimeScope === WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE ||
      snapshot.projectCheckoutScope === WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE
      ? WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE
      : snapshot.projectCheckoutScope
        ?? runtimeScope
        ?? WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE;
  const projected = {
    ...snapshot,
    projectCheckoutScope,
    projects: projectCheckoutScope === WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE ? [] : snapshot.projects,
  };
  ctx.snapshotsByUid.set(projected.uid, projected);
  ctx.snapshotsBySlug.set(projected.slug, projected);
  return projected;
}

function invalidateSnapshot(ctx: BrokerCtx, uid: string): void {
  const cached = ctx.snapshotsByUid.get(uid);
  if (cached) ctx.snapshotsBySlug.delete(cached.slug);
  ctx.snapshotsByUid.delete(uid);
}

async function snapshotForUid(ctx: BrokerCtx, uid: string): Promise<FleetBrokerUserSnapshot | null> {
  const cached = ctx.snapshotsByUid.get(uid);
  if (cached) return cached;
  const snapshot = await ctx.client.userSnapshot(uid);
  return snapshot ? cacheSnapshot(ctx, snapshot) : null;
}

async function snapshotForUidWithProjectMembershipIsolation(
  ctx: BrokerCtx,
  uid: string,
): Promise<FleetBrokerUserSnapshot | null> {
  const snapshot = await snapshotForUid(ctx, uid);
  await ctx.client.reconcileProjectAgentMembership(uid);
  return snapshot;
}

async function snapshotForSlug(ctx: BrokerCtx, slug: string): Promise<FleetBrokerUserSnapshot | null> {
  const cached = ctx.snapshotsBySlug.get(slug);
  if (cached) return cached;
  const uid = await ctx.client.uidForSlug(slug);
  return uid ? snapshotForUid(ctx, uid) : null;
}

function toUserSnapshot(snapshot: FleetBrokerUserSnapshot): UserSnapshot {
  return {
    uid: snapshot.uid,
    slug: snapshot.slug,
    contextTemplateKey: snapshot.contextTemplateKey,
    planInputs: snapshot.planInputs,
    gatewayId: snapshot.gatewayId,
    status: snapshot.status,
    agentIds: snapshot.agentIds,
    restoreAuthority: snapshot.restoreAuthority,
    repoUrl: snapshot.repoUrl,
    mattermostUserId: snapshot.mattermostUserId,
    channels: snapshot.channels,
    ownerName: snapshot.ownerName,
    persona: snapshot.persona,
    timeZone: snapshot.timeZone ?? null,
    projectCheckoutScope: snapshot.projectCheckoutScope,
    projects: snapshot.projects,
    projectAgents: snapshot.projectAgents,
    ...(snapshot.archivedProjectIds ? { archivedProjectIds: snapshot.archivedProjectIds } : {}),
    byotActive: snapshot.byotActive,
    freeTierModelRef: snapshot.freeTierModelRef,
    builderAgentDefault: snapshot.builderAgentDefault,
    systemConfig: snapshot.systemConfig,
    ...(snapshot.provisionedBy === "service" ? { provisionedBy: "service" as const } : {}),
    ...(snapshot.gitKeyHolder ? { gitKeyHolder: snapshot.gitKeyHolder } : {}),
  };
}

export function brokeredServiceProvisioning(
  client: Pick<FleetBrokerClient, "provisioningReadiness" | "registerGitKey">,
): ServiceProvisioningAdapter {
  return {
    readiness: (uid) => client.provisioningReadiness(uid),
    serviceGitKey: (_slug, _holder) => ({ publicKey: "", registered: () => undefined }),
    registerGitKey: async () => ({ ready: true as const }),
  };
}

type GitKeyReleaseContext = Pick<BrokerCtx, "client" | "log" | "isIsolatedGateway">;

async function giveUpGitKey(_ctx: GitKeyReleaseContext, slug: string): Promise<GivenUpUserGitKey> {
  brokeredGitHost.clearCachedHttpToken?.(slug);
  await fsp.rm(path.join(CUSTOMER_KEYS_DIR, slug), { recursive: true, force: true }).catch(() => undefined);
  return "absent";
}

async function giveUpDepartedUserGitKey(ctx: GitKeyReleaseContext, slug: string, erased: boolean): Promise<void> {
  try {
    await giveUpGitKey(ctx, slug);
  } catch (error) {
    if (erased) {
      await fsp.rm(path.join(CUSTOMER_KEYS_DIR, slug), { recursive: true, force: true });
      ctx.log(
        `[remove:${slug}] ✖ git key release failed; deleted the erased user's key without it: ${error instanceof Error ? error.message : String(error)}`,
        { status: "failed" },
      );
      return;
    }
    ctx.log(
      `[remove:${slug}] ✖ git key release failed; the local keypair is kept for the preStop flush and for the next import of this user here, which release it again: ${error instanceof Error ? error.message : String(error)}`,
      { status: "failed" },
    );
  }
}

function ensureUserDirectories(slug: string): void {
  const dir = path.join(CUSTOMERS_DIR, slug);
  fs.mkdirSync(path.join(dir, "projects"), { recursive: true });
  fs.mkdirSync(path.join(dir, "ideas"), { recursive: true });
  fs.mkdirSync(path.join(dir, ".system"), { recursive: true });
}

async function writeUserTemplateFiles(ctx: UserContext): Promise<void> {
  fs.mkdirSync(path.join(ctx.customerDir, "projects"), { recursive: true });
  fs.mkdirSync(path.join(ctx.customerDir, "ideas"), { recursive: true });
  fs.mkdirSync(path.join(ctx.customerDir, ".system"), { recursive: true });
  writeTierTemplateFiles(ctx.customerDir, ctx.contextTemplateKey, ctx.templateVars);
}

async function listProjectsNeedingClone(
  ctx: BrokerCtx,
  slug: string,
): Promise<ProjectCloneTarget[]> {
  const snapshot = await snapshotForSlug(ctx, slug);
  if (!snapshot) return [];
  return projectsNeedingClone(ctx, slug, snapshot.projects);
}

async function projectsNeedingClone(ctx: BrokerCtx, slug: string, projects: readonly FleetBrokerProjectRestore[]): Promise<ProjectCloneTarget[]> {
  return (await Promise.all(projects.map(async (p) => {
    if (p.provisioningState !== undefined && p.provisioningState !== "active") return [];
    if (!projectCheckoutEnabled(p.checkoutEnabled)) {
      ctx.log(`[add:${slug}/${p.projectSlug}] project checkout is turned off by its owner`);
      return [];
    }
    const source = projectRepoSourceFromDoc(p.repoSource);
    const repoSource = source?.workingCopy?.ready ? null : source;
    const target = {
      projectSlug: p.projectSlug,
      giteaRepoName: p.giteaRepoName,
      ...(p.giteaRepoId !== undefined ? { giteaRepoId: p.giteaRepoId } : {}),
      ...(repoSource ? { repoSource } : {}),
    };
    if (!repoSource && !p.giteaRepoName) {
      ctx.log(
        `[add:${slug}/${p.projectSlug}] ✖ no checkout source — the project has no Gitea repo and no GitHub repoSource`,
      );
      return [target];
    }
    if (
      projectCheckoutMatchesSource(
        slug,
        p.projectSlug,
        p.giteaRepoName ?? "",
        repoSource,
        p.giteaRepoId ?? null,
      )
      && userRepositoryHasCanonicalRemote(
        path.join(CUSTOMERS_DIR, slug, "projects", p.projectSlug),
      )
    ) {
      await restoreUserProjectAssets(ctx, slug, p.projectSlug);
      return [];
    }
    return [target];
  }))).flat();
}

async function restoreGithubProjectAgentWorkspaces(slug: string, projects: readonly string[], signal?: AbortSignal): Promise<void> {
  if (projects.length === 0) return;
  signal?.throwIfAborted();
  await brokeredGitHost.ensureRepo(slug, { kind: "project-coaches" });
  await restoreProjectAgentWorkspaces({ customerDir: path.join(CUSTOMERS_DIR, slug), slug, projects, assertCurrent: async () => {
    signal?.throwIfAborted();
  } });
}

type ProjectRosterEntry = { id?: string; workspace?: unknown; cwd?: unknown; sandbox?: Record<string, unknown> };

function projectRosterConfig(current: unknown) {
  return (current as { agents?: { defaults?: ProjectRosterEntry; entries?: Record<string, ProjectRosterEntry>; list?: ProjectRosterEntry[] } })?.agents;
}

function currentProjectEntry(current: unknown, id: string): ProjectRosterEntry | undefined {
  const agents = projectRosterConfig(current);
  return agents?.entries?.[id] ?? agents?.list?.find(agent => agent.id === id);
}

function githubCheckoutReady(snapshot: FleetBrokerUserSnapshot, projectId: string): boolean {
  const project = snapshot.projects.find(row => row.projectSlug === projectId);
  return snapshot.projectCheckoutScope === "workspace-and-projects" && project?.repoSource?.provider === "github" &&
    projectCheckoutEnabled(project.checkoutEnabled) &&
    projectCheckoutMatchesSource(snapshot.slug, projectId, project.giteaRepoName ?? "", project.repoSource.workingCopy?.ready ? null : project.repoSource, project.giteaRepoId ?? null) &&
    userRepositoryHasCanonicalRemote(path.join(CUSTOMERS_DIR, snapshot.slug, "projects", projectId));
}

async function initializeGithubProjectAgentWorkspaces(slug: string, projectAgents: readonly Record<string, unknown>[]): Promise<void> {
  const customerDir = path.join(CUSTOMERS_DIR, slug);
  for (const entry of projectAgents) {
    const id = String(entry.id), parsed = parseAgentId(id);
    if (parsed.kind !== "project" || entry.workspace !== projectAgentWorkspace(customerDir, parsed.project)) continue;
    const identity = entry.identity as { name: string; emoji: string };
    await initializeRelocatedProjectAgent({ customerDir, project: parsed.project, ...identity });
  }
}

async function prepareBrokerProjectWorkspaces(ctx: BrokerCtx, snapshot: FleetBrokerUserSnapshot,
  projectAgents: NonNullable<UserSnapshot["projectAgents"]>,
  options: { signal?: AbortSignal; migrationId?: string }): Promise<void> {
  const selected = activeAgentProjectIds(projectAgents);
  const githubProjectAgents = projectAgents.filter(agent => agent.githubBacked && selected.has(agent.projectId)).map(agent => agent.projectId);
  await restoreGithubProjectAgentWorkspaces(snapshot.slug, githubProjectAgents, options.signal);
  if (snapshot.projectCheckoutScope !== "workspace-and-projects") return;
  if (selected.size === 0) return;
  const projects = snapshot.projects.filter(project => selected.has(project.projectSlug));
  const missing = [...selected].filter(id => !projects.some(project => project.projectSlug === id));
  if (missing.length > 0) throw new Error(`Project Agent checkout source is unavailable: ${missing.join(", ")}`);
  const { pending } = await cloneMissingProjects({
    listProjectsNeedingClone: slug => projectsNeedingClone(ctx, slug, projects),
    cloneProjectRepo: (slug, project, repo, opts) => cloneProjectRepoForTarget(ctx, slug, project, repo, opts),
    isIsolatedGateway: ctx.isIsolatedGateway,
    isConfiguredUser: isConfiguredGatewayUser,
    log: ctx.log,
  }, snapshot.slug, { signal: options.signal, ...(options.migrationId ? { githubCheckouts: "defer" as const } : {}) });
  if (pending.length > 0) throw new Error(`Project checkout is not ready for Native agent registration: ${pending.join(", ")}`);
}

async function restoreUserProjectAssets(ctx: BrokerCtx, slug: string, project: string): Promise<void> {
  if (!ctx.isIsolatedGateway()) return;
  const projects = path.join(CUSTOMERS_DIR, slug, "projects");
  const dir = path.join(projects, project);
  if (await readProjectRestoreReady(dir, slug, project)) return;
  if (isGithubProjectCheckpoint(dir)) {
    await writeProjectRestoreReady(dir, slug, project);
    return;
  }
  await prepareUserProjectAssets({ projects, slug, project, hydrate: createBrokeredProjectBlobHydrator(ctx.client), log: ctx.log });
}

async function cloneProjectRepoForTarget(
  ctx: BrokerCtx,
  userSlug: string,
  projectSlug: string,
  giteaRepoName: string | null,
  opts?: ProjectCloneOptions,
): Promise<boolean> {
  const cloned = await cloneProjectRepo(userSlug, projectSlug, giteaRepoName ?? "", opts);
  if (cloned) await restoreUserProjectAssets(ctx, userSlug, projectSlug);
  return cloned;
}

function coachToken(
  mmUpdate: MmUpdate | null,
  brokerSnapshot: Awaited<ReturnType<typeof snapshotForUid>>,
): string | null {
  if (typeof mmUpdate?._coachPersonalToken === "string") {
    return mmUpdate._coachPersonalToken;
  }
  return brokerSnapshot?.coachToken ?? null;
}

async function materializeUserBrokerProfiles(
  agentIds: string[],
  slug: string,
  logFn: (message: string) => void,
  secretMaterial: SecretMaterialLedger,
  logPrefix = `[add:${slug}]`,
): Promise<void> {
  const openRouterBaseUrl = process.env.OPENROUTER_BASE_URL?.trim();
  const platformOpenAiBaseUrl = process.env.PLATFORM_OPENAI_BASE_URL?.trim();
  const metaBaseUrl = process.env.PLATFORM_META_BASE_URL?.trim();
  const platformVertexBaseUrl = process.env.PLATFORM_VERTEX_BASE_URL?.trim();
  const materialized = await materializeBrokerProfilesForAgents(agentIds, {
    logFn,
    ...(openRouterBaseUrl
      ? { openRouter: openRouterCatalogInputForBaseUrl(openRouterBaseUrl) }
      : {}),
    ...(platformOpenAiBaseUrl
      ? { openAi: openAiCatalogInputForBaseUrl(platformOpenAiBaseUrl) }
      : {}),
    ...(metaBaseUrl ? { meta: metaCatalogInputForBaseUrl(metaBaseUrl) } : {}),
    ...(platformVertexBaseUrl
      ? { vertex: vertexCatalogInputForBaseUrl(platformVertexBaseUrl) }
      : {}),
  });
  if (materialized.materialized > 0) {
    secretMaterial.noteAuthStore(brokerProfileMaterializationReason(materialized.materialized));
    logFn(`${logPrefix} broker model profiles materialized before config hot-reload`);
  }
  if (materialized.deferred.length > 0) {
    logFn(
      `${logPrefix} broker profile deferred for ${materialized.deferred.join(", ")}` +
        ` — ${materialized.deferralReason ?? "openclaw refused the secrets apply"};` +
        ` the post-boot sweep retries it`,
    );
  }
  if (materialized.deferred.length > 0) {
    throw new Error(`Agent model profiles are not ready: ${materialized.deferred.join(", ")}`);
  }
}

async function writeMountAccountSecrets(
  slug: string,
  accountId: string,
  defaultAgentPat: string,
  projectAgents: Parameters<typeof mattermostProjectAccountSecretChange>[1],
  evictionSlugs: readonly string[],
): Promise<{ changed: boolean }> {
  const projectSecretChange = mattermostProjectAccountSecretChange(slug, projectAgents);
  return updateMattermostAccountSecrets(OPENCLAW_DIR, {
    set: { [accountId]: defaultAgentPat, ...projectSecretChange.set },
    remove: [...projectSecretChange.remove, ...evictionSlugs.map((evicted) => `${evicted}-coach`)],
    removePrefixes: evictionSlugs.map((evicted) => `${evicted}-proj-`),
  });
}

function brokerProfileMaterializationReason(materialized: number): string | null {
  if (materialized === 0) return null;
  return `broker model profiles materialized for ${materialized} agent(s)`;
}

async function mountPatchSecretMaterialReasons(
  ctx: BrokerCtx,
  before: unknown,
  noop: boolean,
): Promise<string[]> {
  if (noop) return [];
  return configSecretMaterialChangeReasons(before, (await ctx.rpc.configGet()).config);
}

function agentIdsFromEntries(entries: ReadonlyArray<Record<string, unknown>>): string[] {
  return entries.flatMap((entry) => (typeof entry.id === "string" ? [entry.id] : []));
}

type PolicySnapshot = UserSnapshot & Pick<FleetBrokerUserSnapshot, "resolvedPolicy">;

function snapshotWithResolvedPolicy(snapshot: UserSnapshot, brokerSnapshot: FleetBrokerUserSnapshot): PolicySnapshot {
  return brokerSnapshot.resolvedPolicy
    ? { ...snapshot, resolvedPolicy: brokerSnapshot.resolvedPolicy }
    : snapshot;
}

function initialHouseDefaultAgentPatch(snapshot: PolicySnapshot) {
  return byosDefaultAgentConfigPatch(platformDefaultAgentModelInputForUser(snapshot.slug, snapshot));
}

function sharedByosubSuppressed(snapshot: UserSnapshot): boolean {
  if (snapshot.byotActive !== true || isConfiguredGatewayUser(snapshot.slug)) return false;
  const provider = snapshot.systemConfig?.byot?.provider;
  return provider !== undefined &&
    MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS[provider as keyof typeof MODEL_CREDENTIAL_MATERIALIZER_PROVIDERS]?.mode === "oauth";
}

function userModelCredentialsActive(snapshot: UserSnapshot): boolean {
  return snapshot.byotActive === true && !sharedByosubSuppressed(snapshot);
}

function initialDefaultAgentModelSelection(snapshot: PolicySnapshot): UserAgentModelDefault | null {
  if (userModelCredentialsActive(snapshot)) return null;
  const housePatch = initialHouseDefaultAgentPatch(snapshot);
  if (housePatch) return housePatch.agents.list[0].model as UserAgentModelDefault;
  const agentId = `octogee-${snapshot.slug}-coach`;
  return snapshot.systemConfig?.agentModels?.[agentId]
    ?? parseUserAgentModelDefault(snapshot.builderAgentDefault);
}

function initialDefaultAgentTools(snapshot: PolicySnapshot, current: unknown) {
  if (userModelCredentialsActive(snapshot)) return current;
  const tools = initialHouseDefaultAgentPatch(snapshot)?.agents.list[0].tools;
  return tools ? convergedDefaultAgentToolsValue(current, tools) : current;
}

function platformModelDefaults(
  selection: UserAgentModelDefault | null,
): Record<string, object> | null {
  if (!selection) return null;
  const refs = [selection.primary, ...selection.fallbacks].filter(isPlatformProviderRef);
  return refs.length > 0 ? Object.fromEntries(refs.map((ref) => [ref, {}])) : null;
}

function userAgentDefaults(
  current: unknown,
  defaultAgentModelDefaults: Record<string, object> | null,
  isolatedGateway: boolean,
): Record<string, unknown> {
  if (isolatedGateway) {
    return {
      ...(defaultAgentModelDefaults ? { models: defaultAgentModelDefaults } : {}),
      authInheritance: { agentId: SAFE_DEFAULT_AGENT_ID },
    };
  }
  const platform = platformModelAllowlistPatch(current, false).agents.defaults;
  const models = { ...platform.models };
  for (const [ref, definition] of Object.entries(defaultAgentModelDefaults ?? {})) {
    if (models[ref] === undefined) models[ref] = definition;
  }
  return { models, modelPolicy: platform.modelPolicy };
}

function userGatewayAgentRoster(
  current: unknown,
  slug: string,
  userAgentEntries: readonly unknown[],
  isolatedGateway: boolean,
): unknown[] {
  const nextAgents = replaceUserAgentsInFullAgentList(
    current,
    slug,
    preserveMountedAgentModels(current, userAgentEntries),
  );
  const roster = gatewayAgentRoster(nextAgents, isolatedGateway ? slug : "");
  return isolatedGateway
    ? orderIsolatedGatewayRoster(
      [...roster, buildSafeDefaultAgent()],
      `octogee-${slug}-coach`,
      SAFE_DEFAULT_AGENT_ID,
    )
    : roster;
}

function convergedConfigRpc(ctx: BrokerCtx): BrokerCtx["rpc"] {
  return {
    ...ctx.rpc,
    configPatch: (
      patch: object,
      baseHash: string,
      options?: { replacePaths?: readonly string[] },
    ) => ctx.rpc.configPatchAndWaitForChange(patch, baseHash, options),
  };
}

async function captureRoutingActivationBaseline(
  ctx: BrokerCtx,
  accountId: string,
  projectAccounts: Readonly<Record<string, unknown>>,
): Promise<{ accountIds: string[]; baseline: Record<string, number> }> {
  const accountIds = [accountId, ...Object.keys(projectAccounts)];
  return {
    accountIds,
    baseline: await captureMattermostRoutingActivationBaseline(ctx.rpc, accountIds),
  };
}

interface HotReloadSecretCheck {
  slug: string;
  agentIds: readonly string[];
  accountIds: readonly string[];
  configReloadedSecrets: boolean;
  awaitConfigRevision?: boolean;
}

function degradedAuthStoreAgentId(ownerId: string): string | null {
  try {
    const tuple = JSON.parse(ownerId);
    if (!Array.isArray(tuple) || tuple.length !== 2 || typeof tuple[0] !== "string") return null;
    const relative = path.relative(AGENTS_DIR, tuple[0]);
    if (!relative || relative.startsWith("..") || path.isAbsolute(relative)) return null;
    return relative.split(path.sep)[0] || null;
  } catch {
    return null;
  }
}

function degradedOwnerBelongsToOtherUser(
  owner: DegradedSecretOwner,
  slug: string,
  accountIds: ReadonlySet<string>,
  agentIds: ReadonlySet<string>,
): boolean {
  if (owner.ownerKind === "account") {
    if (owner.ownerId.startsWith("mattermost:")) {
      const accountId = owner.ownerId.slice("mattermost:".length);
      return !accountIds.has(accountId) && accountId !== `${slug}-coach` && !accountId.startsWith(`${slug}-proj-`);
    }
    const ownerAgentId = degradedAuthStoreAgentId(owner.ownerId);
    return ownerAgentId !== null && !agentIds.has(ownerAgentId) && !agentIdBelongsToSlug(ownerAgentId, slug);
  }
  if (owner.ownerKind === "capability" && owner.ownerId.startsWith("memory-provider:")) {
    const ownerAgentId = owner.ownerId.slice("memory-provider:".length);
    return !agentIds.has(ownerAgentId) && !agentIdBelongsToSlug(ownerAgentId, slug);
  }
  return false;
}

async function secretsResolvedByConfigHotReload(
  ctx: BrokerCtx,
  logPrefix: string,
  check: HotReloadSecretCheck | undefined,
  signal?: AbortSignal,
): Promise<boolean> {
  if (!check?.configReloadedSecrets || !ctx.rpc.degradedSecretsStatus) return false;
  try {
    if (check.awaitConfigRevision) {
      await waitForAppliedConfigRevision(ctx.rpc, check.slug, { signal });
    }
    const owners = await ctx.rpc.degradedSecretsStatus();
    const accounts = new Set(check.accountIds);
    const agents = new Set(check.agentIds);
    if (owners.some((owner) => !degradedOwnerBelongsToOtherUser(owner, check.slug, accounts, agents))) {
      return false;
    }
    ctx.log(`${logPrefix} secrets.reload skipped — config hot-reload resolved secrets`);
    return true;
  } catch (error) {
    ctx.log(`${logPrefix} ⚠ degraded secret status unreadable (${String(error)}); reloading secrets`);
    return false;
  }
}

async function reloadRuntimeSecretsIfChanged(
  ctx: BrokerCtx,
  logPrefix: string,
  ledger: SecretMaterialLedger,
  signal?: AbortSignal,
  hotReloadSecretCheck?: HotReloadSecretCheck,
): Promise<void> {
  if (!ledger.changed) {
    ctx.log(`${logPrefix} secrets.reload skipped — no secret material changed`);
    return;
  }
  if (!ledger.authStoreChanged && (await secretsResolvedByConfigHotReload(ctx, logPrefix, hotReloadSecretCheck, signal))) return;
  const precedingWrites = ledger.reasons.join("; ");
  ctx.log(`${logPrefix} secrets.reload — ${precedingWrites}`);
  await reloadRuntimeSecrets(ctx, logPrefix, { precedingWrites, signal });
}

function isSecretsReloadUnavailable(error: unknown): boolean {
  if (!(error instanceof OpenclawWireError) || error.code !== "rpc-error") return false;
  const details = error.details as { serverCode?: unknown } | undefined;
  return details?.serverCode === "UNAVAILABLE";
}

async function secretsReloadAfterSupersession(
  ctx: BrokerCtx,
  logPrefix: string,
  opts: { precedingWrites?: string; signal?: AbortSignal },
): Promise<Awaited<ReturnType<GatewayRpcClient["secretsReload"]>>> {
  try {
    return await ctx.rpc.secretsReload();
  } catch (error) {
    if (!isSecretsReloadUnavailable(error)) throw error;
    ctx.log(
      `${logPrefix} ⚠ secrets.reload refused (${String(error)}); waiting for the newer config write to apply, then reloading once more`,
    );
  }
  await waitForAppliedConfigRevision(ctx.rpc, "", {
    signal: opts.signal,
    logPrefix,
    acceptSupersedingRevision: true,
  });
  try {
    return await ctx.rpc.secretsReload();
  } catch (error) {
    if (!isSecretsReloadUnavailable(error)) throw error;
    throw new Error(
      `${logPrefix} secrets.reload was refused twice after: ${opts.precedingWrites ?? "an unrecorded config write"} ` +
        `(${String(error)}; the gateway log names the superseding write)`,
      { cause: error },
    );
  }
}

async function reloadRuntimeSecrets(
  ctx: BrokerCtx,
  logPrefix: string,
  opts: { precedingWrites?: string; signal?: AbortSignal } = {},
): Promise<void> {
  const result = await secretsReloadAfterSupersession(ctx, logPrefix, opts);
  const warningCount = result.warningCount ?? 0;
  if (result.ok !== true) {
    throw new Error(`${logPrefix} secrets.reload did not acknowledge success`);
  }
  if (warningCount === 0) {
    ctx.log(`${logPrefix} secrets.reload complete`);
    return;
  }
  const warningLabel = warningCount === 1 ? "warning" : "warnings";
  ctx.log(`${logPrefix} secrets.reload complete with ${warningCount} ${warningLabel}`);
}

function throwIfConfigApplicationWaitAborted(signal: AbortSignal | undefined): void {
  if (signal?.aborted) throw signal.reason ?? new Error("config application wait aborted");
}

export async function waitForAppliedConfigRevision(
  rpc: Pick<GatewayRpcClient, "configGet">,
  slug: string,
  opts: {
    timeoutMs?: number;
    pollIntervalMs?: number;
    signal?: AbortSignal;
    logPrefix?: string;
    /** Settle once the runtime has applied whatever revision is current, instead of
     *  the exact revision observed first. Revisions are cumulative, so an additive
     *  write from a concurrent lane never fails this wait. */
    acceptSupersedingRevision?: boolean;
  } = {},
): Promise<void> {
  const logPrefix = opts.logPrefix ?? `[import:${slug}]`;
  const timeoutMs = opts.timeoutMs ?? CONFIG_PATCH_DEADLINE_MS;
  const pollIntervalMs = opts.pollIntervalMs ?? 250;
  const deadline = Date.now() + timeoutMs;
  let lastReadError: string | null = null;
  let targetRevisionHash: string | null = null;
  let appliedConfigHash: string | null = null;
  const idle = (): Promise<void> => new Promise<void>((resolve) =>
    setTimeout(resolve, Math.max(0, Math.min(pollIntervalMs, deadline - Date.now()))));
  // The patch this waits on is what makes the runtime reload, and a reloading
  // runtime refuses the socket every poll opens. A read that fails is therefore
  // the expected shape of "not applied yet", not a failed import.
  const readSnapshot = async (): Promise<ConfigGetResult | null> => {
    throwIfConfigApplicationWaitAborted(opts.signal);
    try {
      const snapshot = await rpc.configGet();
      throwIfConfigApplicationWaitAborted(opts.signal);
      return snapshot;
    } catch (error) {
      throwIfConfigApplicationWaitAborted(opts.signal);
      if (!(error instanceof OpenclawWireError &&
          (error.code === "connect-failed" || error.code === "timeout"))) throw error;
      lastReadError = error instanceof Error ? error.message : String(error);
      return null;
    }
  };
  const observe = (snapshot: ConfigGetResult): boolean => {
    if (opts.acceptSupersedingRevision) {
      targetRevisionHash = snapshot.configRevisionHash;
    } else {
      targetRevisionHash ??= snapshot.configRevisionHash;
      if (snapshot.configRevisionHash !== targetRevisionHash) {
        throw new Error(
          `${logPrefix} config revision changed while waiting ` +
            `(expected=${targetRevisionHash}, observed=${snapshot.configRevisionHash})`,
        );
      }
    }
    appliedConfigHash = snapshot.appliedConfigHash;
    return targetRevisionHash === appliedConfigHash;
  };
  for (;;) {
    const snapshot = await readSnapshot();
    if (snapshot !== null && observe(snapshot)) return;
    if (Date.now() >= deadline) break;
    await idle();
  }
  if (targetRevisionHash === null) {
    throw new Error(
      `${logPrefix} config revision was unreadable for ${timeoutMs}ms: ${lastReadError}`,
    );
  }
  throw new Error(
    `${logPrefix} active config did not reach revision ${targetRevisionHash} ` +
      `within ${timeoutMs}ms (applied=${appliedConfigHash ?? lastReadError ?? "none"})`,
  );
}

async function requiredDefaultAgentMattermostAccount(
  ctx: BrokerCtx,
  slug: string,
  account: ReturnType<typeof buildMattermostAccounts>[string] | undefined,
) {
  if (account) return account;
  await quarantineMalformedDefaultAgentMattermostAccount(slug, convergedConfigRpc(ctx), ctx.configCache, ctx.log);
  throw new Error(`[add:${slug}] fleet broker account fragment was empty`);
}

function projectMountPolicy(
  current: unknown,
  patch: Record<string, unknown>,
  snapshot: PolicySnapshot,
  isolatedGateway: boolean,
): Record<string, unknown> {
  if (isolatedGateway || userModelCredentialsActive(snapshot)) return patch;
  return userMountConfigPatch(current, patch, snapshot.slug, mountSafeModelRef(snapshot), {
    gatewayEnv: process.env,
    forceSafeAll: sharedByosubSuppressed(snapshot),
  });
}

function mountSafeModelRef(snapshot: PolicySnapshot): string {
  const selected = initialDefaultAgentModelSelection(snapshot)?.primary;
  if (selected && catalogEntryForModelRef(selected)) return selected;
  return parseUserAgentModelDefault(snapshot.builderAgentDefault)?.primary
    ?? DEFAULT_HOUSE_MODEL_REF;
}

function buildUserProjectAgents(
  snapshot: FleetBrokerUserSnapshot,
  projectAgents: NonNullable<UserSnapshot["projectAgents"]>,
  identity: ReturnType<typeof resolveDefaultAgentIdentity>,
  options: { ownerMmUserId?: string | null; isolatedGateway: boolean; currentConfig?: unknown },
): Array<Record<string, unknown>> {
  const { ownerMmUserId, isolatedGateway, currentConfig } = options;
  const githubWorkspaces = new Map(projectAgents.filter(agent => agent.githubBacked).map(agent => {
    const sandbox = currentProjectEntry(currentConfig, projectAgentId(snapshot.slug, agent.projectId))?.sandbox;
    return [agent.projectId, {
      checkoutReady: isolatedGateway && githubCheckoutReady(snapshot, agent.projectId),
      sandboxMode: sandbox?.mode ?? projectRosterConfig(currentConfig)?.defaults?.sandbox?.mode ?? "off",
      sandbox,
      defaultCwd: projectRosterConfig(currentConfig)?.defaults?.cwd,
    }] as const;
  }));
  return buildProjectAgents({
    slug: snapshot.slug,
    customerDir: path.join(CUSTOMERS_DIR, snapshot.slug),
    agentsDir: AGENTS_DIR,
    defaultAgent: {
      name: identity.name,
      emoji: identity.emoji,
      model: platformProjectAgentModelForUser(snapshot.slug, snapshot) ?? DEFAULT_AGENT.model,
    },
    projectAgents,
    githubWorkspaces,
    ownerMmUserId,
    hostCode: isolatedGateway ? "builder-full" : "customer-restricted",
  });
}

function pendingProjectActivationAccountIds(slug: string, projectAgents: NonNullable<UserSnapshot["projectAgents"]>): string[] {
  return projectAgents.filter((agent) => agent.enabled && agent.status === "provisioning" && agent.activationId && agent.token)
    .map((agent) => `${slug}-proj-${agent.projectId}`);
}

function markPendingProjectActivations(reason: string, accountIds: string[], baseline: Record<string, number>): boolean {
  if (accountIds.length === 0) return false;
  markMattermostRoutingActivationPending(OPENCLAW_DIR, reason, accountIds, baseline);
  return true;
}

function brokerUserMountAccountsPatch(
  current: unknown,
  input: Pick<BrokerUserMountConfig, "evictionSlugs" | "brokerSnapshot" | "accountId" | "accountEntry" | "projectAccounts" | "normalizeAccountEndpoints"> & { slug: string },
): Record<string, unknown> {
  const coach = mountedCoachAccount(current, input.brokerSnapshot, input.accountEntry);
  const accounts = mattermostAccountEndpointsForTarget(
    current, { [input.accountId]: coach, ...input.projectAccounts }, input.normalizeAccountEndpoints,
  );
  return mountMattermostAccountsPatch(current, input.slug, input.evictionSlugs, accounts);
}

function mountMattermostAccountsPatch(
  current: unknown,
  slug: string,
  evictionSlugs: string[],
  userAccounts: Record<string, unknown>,
): Record<string, unknown> {
  return {
    ...userAccounts,
    ...staleProjectAgentAccountNulls(current, slug, Object.keys(userAccounts)),
    ...(evictionSlugs.length > 0
      ? buildRemoveUserAccountsPatch(current, evictionSlugs).channels.mattermost.accounts
      : {}),
  };
}

function buildDefaultAgentEntry(
  snapshot: PolicySnapshot,
  defaultAgent: {
    agentId: string;
    identity: ReturnType<typeof resolveDefaultAgentIdentity>;
    customerMmUserId: string | null | undefined;
    isolatedGateway: boolean;
    modelSelection: UserAgentModelDefault | null;
  },
): ReturnType<typeof buildUserAgent> {
  const agentEntry = buildUserAgent({
    uid: snapshot.uid,
    slug: snapshot.slug,
    customerDir: path.join(CUSTOMERS_DIR, snapshot.slug),
    agentDir: path.join(AGENTS_DIR, defaultAgent.agentId, "agent"),
    defaultAgent: { name: defaultAgent.identity.name, emoji: defaultAgent.identity.emoji, model: DEFAULT_AGENT.model },
    customerMmUserId: defaultAgent.customerMmUserId,
    default: defaultAgent.isolatedGateway,
    hostCode: defaultAgent.isolatedGateway ? "builder-full" : "customer-restricted",
    ...(platformOpenAiEmbeddingsEnabled()
      ? { memorySearch: platformOpenAiEmbeddingMemorySearch(defaultAgent.agentId) }
      : {}),
  });
  if (defaultAgent.modelSelection) agentEntry.model = defaultAgent.modelSelection;
  agentEntry.tools = initialDefaultAgentTools(snapshot, agentEntry.tools);
  return agentEntry;
}

const ASSIGNED_ROSTER_IDENTITY_CHANGED = "Assigned Shared Native roster identity changed";

function isManagedAssignedWorkspaceRelocation(slug: string | undefined, agent: Record<string, unknown>, workspace: unknown): boolean {
  if (slug === undefined) return false;
  const parsed = parseAgentId(String(agent.id));
  if (parsed.kind !== "project" || parsed.username !== slug) return false;
  const customerDir = path.join(CUSTOMERS_DIR, slug);
  const checkout = path.join(customerDir, "projects", parsed.project);
  const privateWorkspace = projectAgentWorkspace(customerDir, parsed.project);
  return (workspace === checkout && agent.workspace === privateWorkspace) ||
    (workspace === privateWorkspace && agent.workspace === checkout);
}

function inspectAssignedIdentityAgents(current: unknown, expected: readonly Record<string, unknown>[], relocationSlug?: string) {
  const agents = (current as { agents?: { entries?: Record<string, Record<string, unknown>>; list?: Array<Record<string, unknown>> } })?.agents;
  const roster = agents?.entries ? Object.entries(agents.entries).map(([id, agent]): Record<string, unknown> => ({ ...agent, id })) : agents?.list ?? [];
  const missing: string[] = [];
  const relocating: Record<string, unknown>[] = [];
  for (const agent of expected) {
    const matches = roster.filter(value => value.id === agent.id);
    if (matches.length === 0) {
      missing.push(String(agent.id));
      continue;
    }
    if (matches.length !== 1 || agent.agentDir !== undefined && matches[0].agentDir !== agent.agentDir) throw new Error(ASSIGNED_ROSTER_IDENTITY_CHANGED);
    if (matches[0].workspace === agent.workspace) continue;
    if (!isManagedAssignedWorkspaceRelocation(relocationSlug, agent, matches[0].workspace)) throw new Error(ASSIGNED_ROSTER_IDENTITY_CHANGED);
    relocating.push(agent);
  }
  return { missing, relocating };
}

function verifyAssignedIdentityRelocations(current: unknown, relocating: readonly Record<string, unknown>[], slug: string): void {
  if (relocating.length === 0) return;
  if (inspectAssignedIdentityAgents(current, relocating, slug).missing.length > 0) throw new Error(ASSIGNED_ROSTER_IDENTITY_CHANGED);
}

interface AssignedWorkspaceIdentityInput {
  snapshot: UserSnapshot;
  brokerSnapshot: FleetBrokerUserSnapshot;
  agentEntry: Record<string, unknown>;
  projectAgentEntries: Record<string, unknown>[];
  accountEntry: object;
  projectAccounts: Record<string, unknown>;
  accountTokens: Record<string, unknown>;
  bindings: Array<{ agentId?: unknown }>;
  callOpts: AddUserConfigPatchOptions;
}

function currentAssignedIdentityOwner(input: { current: FleetBrokerUserSnapshot | null; snapshot: UserSnapshot; assigned: FleetBrokerAssignmentRosterEntry[]; gatewayId?: string; podUid?: string }): boolean {
  const { current, snapshot, assigned, gatewayId, podUid } = input;
  return !!gatewayId && !!podUid && current?.uid === snapshot.uid && current.slug === snapshot.slug && current.gatewayId === gatewayId && current.status === "complete" && assigned.length === 1 &&
    Number.isSafeInteger(assigned[0].epoch) && assigned[0].epoch >= 0;
}

function assertAssignedIdentityMode(input: AssignedWorkspaceIdentityInput, current: FleetBrokerUserSnapshot, assigned: FleetBrokerAssignmentRosterEntry): void {
  if (input.callOpts?.migrationId) {
    const restore = current.restoreAuthority;
    if (!restore || restore.migrationId !== input.callOpts.migrationId || restore.uid !== input.snapshot.uid || restore.slug !== input.snapshot.slug || restore.gatewayId !== current.gatewayId || restore.assignmentEpoch !== assigned.epoch) throw new Error("Shared restore identity authority is missing or changed");
  } else if (assigned.state !== "serving" || current.restoreAuthority !== undefined || current.runtimeMutationFenced !== false) throw new Error("Ordinary Shared identity capture requires unfenced serving custody");
}

async function readAssignedWorkspaceIdentityAuthority(ctx: BrokerCtx, input: AssignedWorkspaceIdentityInput, retiredAgentIds: readonly string[] = []) {
  input.callOpts?.signal?.throwIfAborted();
  const { snapshot } = input;
  const [current, assignments] = await Promise.all([ctx.client.userSnapshot(snapshot.uid), ctx.client.assignmentRoster()]);
  const assigned = assignments.filter(value => value.uid === snapshot.uid);
  const gatewayId = process.env.GATEWAY_ID?.trim(), podUid = process.env.POD_UID?.trim();
  if (!currentAssignedIdentityOwner({ current, snapshot, assigned, gatewayId, podUid })) throw new Error("Assigned Shared workspace identity authority changed");
  assertAssignedIdentityMode(input, current!, assigned[0]);
  const currentProjects = (current!.projectAgents ?? []).map(project => projectAgentId(snapshot.slug, project.projectId));
  if (retiredAgentIds.some(agentId => current!.agentIds.includes(agentId) || currentProjects.includes(agentId))) {
    throw new Error("Assigned Shared identity roster changed");
  }
  const custody: MigrationTargetIdentityCustody = { ...(input.callOpts?.migrationId ? { migrationId: input.callOpts.migrationId } : {}), uid: snapshot.uid, gatewayId: gatewayId!, podUid: podUid!, assignmentEpoch: assigned[0].epoch };
  return { custody, restoreAuthority: current!.restoreAuthority };
}

function assignedWorkspaceIdentityManifest(input: AssignedWorkspaceIdentityInput): MigrationActivationManifest {
  const { snapshot } = input;
  const agentId = String(input.agentEntry.id);
  return { version: 2, slug: snapshot.slug, appliedFingerprint: snapshotConfigFingerprint(input.brokerSnapshot), agentId, accountId: `${snapshot.slug}-coach`, agent: input.agentEntry,
    mattermostAccount: { ...input.accountEntry, botToken: input.accountTokens[`${snapshot.slug}-coach`] }, bindings: input.bindings.filter(binding => binding.agentId === agentId), projectAgents: input.projectAgentEntries.map(agent => {
      const parsed = parseAgentId(String(agent.id));
      if (parsed.kind !== "project" || parsed.username !== snapshot.slug) throw new Error("Assigned Shared identity project is foreign");
      const accountId = `${snapshot.slug}-proj-${parsed.project}`;
      return { agentId: String(agent.id), accountId, agent, mattermostAccount: { ...(input.projectAccounts[accountId] as object), botToken: input.accountTokens[accountId] }, bindings: input.bindings.filter(binding => binding.agentId === agent.id) };
    }) };
}

async function optionalAssignedIdentityManifest(slug: string): Promise<MigrationActivationManifest | null> {
  try { return await readActivationManifest(OPENCLAW_DIR, slug); }
  catch (error) { if ((error as NodeJS.ErrnoException).code === "ENOENT") { return null; } throw error; }
}

type AssignedIdentityAuthority = Awaited<ReturnType<typeof readAssignedWorkspaceIdentityAuthority>>;

function assignedIdentityCurrent(ctx: BrokerCtx, input: AssignedWorkspaceIdentityInput, authority: AssignedIdentityAuthority, retained: MigrationActivationManifest | null, retiredAgentIds?: readonly string[]) {
  return async () => {
    if (!isDeepStrictEqual(await readAssignedWorkspaceIdentityAuthority(ctx, input, retiredAgentIds), authority)) throw new Error("Assigned Shared workspace identity authority changed");
    if (!isDeepStrictEqual(await optionalAssignedIdentityManifest(input.snapshot.slug), retained)) throw new Error("Assigned Shared workspace identity capture changed");
    input.callOpts?.signal?.throwIfAborted();
  };
}

function assertAssignedCaptureBinding(capture: TargetWorkspaceIdentities, authority: AssignedIdentityAuthority): void {
  assertTargetIdentityCustody(capture, { ...(capture.migrationId ? { migrationId: capture.migrationId } : {}),
    ...(capture.assignmentEpoch === undefined ? {} : { assignmentEpoch: authority.custody.assignmentEpoch }), uid: authority.custody.uid, gatewayId: authority.custody.gatewayId, podUid: authority.custody.podUid });
}

function assignedCaptureIsCurrentMount(capture: TargetWorkspaceIdentities | undefined, custody: MigrationTargetIdentityCustody): boolean {
  return capture !== undefined && capture.migrationId === custody.migrationId && capture.assignmentEpoch === custody.assignmentEpoch;
}

async function retainAssignedIdentityCapture(ctx: BrokerCtx, input: AssignedWorkspaceIdentityInput, state: { authority: AssignedIdentityAuthority; previous: MigrationActivationManifest | null; missing: string[] }): Promise<MigrationActivationManifest> {
  const { authority, previous, missing } = state;
  const capture = previous?.targetWorkspaceIdentities;
  if (capture) {
    const custody = { ...authority.custody };
    if (input.callOpts?.migrationId && capture.assignmentEpoch === undefined) delete custody.assignmentEpoch;
    assertTargetIdentityCustody(capture, custody);
    const ids = [String(input.agentEntry.id), ...input.projectAgentEntries.map(agent => String(agent.id))];
    if (!isDeepStrictEqual([previous.agentId, ...previous.projectAgents.map(agent => agent.agentId)].sort(), ids.sort())) throw new Error("Assigned Shared identity roster changed");
    return previous;
  }
  if (previous) throw new Error("Assigned Shared identity capture cannot replace an unfinished migration manifest");
  const manifest = assignedWorkspaceIdentityManifest(input);
  const retained = { ...manifest, targetWorkspaceIdentities: await captureTargetWorkspaceIdentities(input.snapshot.slug, missing, resolveOpenClawStateDir(), authority.custody, privateProjectWorkspaceAgentIds(manifest)) };
  await assignedIdentityCurrent(ctx, input, authority, null)();
  await writeActivationManifest(OPENCLAW_DIR, retained);
  return retained;
}

interface AssignedWorkspaceIdentityReplay {
  restore: () => Promise<void>;
  complete: () => Promise<void>;
  verifyRoster: (current: unknown) => void;
  detachRetired?: () => Promise<void>;
}

interface AssignedWorkspaceIdentityReplayState {
  authority: AssignedIdentityAuthority;
  previous: MigrationActivationManifest | null;
  sameMount: boolean;
  ids: string[];
  missing: string[];
  verifyRoster: AssignedWorkspaceIdentityReplay["verifyRoster"];
}

async function replayRetiredSharedProjectIdentities(ctx: BrokerCtx, input: AssignedWorkspaceIdentityInput, state: AssignedWorkspaceIdentityReplayState): Promise<AssignedWorkspaceIdentityReplay | undefined> {
  const { authority, previous, sameMount, ids, missing, verifyRoster } = state;
  const capture = previous?.targetWorkspaceIdentities;
  if (!previous || !capture || !sameMount || capture.migrationId || previous.sourceWorkspaceIdentities) return;
  const previousIds = activationManifestAgentIds(previous);
  const retiredAgentIds = previousIds.filter(agentId => !ids.includes(agentId));
  const keptFiles = capture.files.filter(file => ids.includes(file.agentId));
  if (retiredAgentIds.length === 0 || previous.agentId !== ids[0] || ids.some(agentId => !previousIds.includes(agentId)) ||
      missing.some(agentId => !keptFiles.some(file => file.agentId === agentId))) return;
  const slug = input.snapshot.slug;
  const assertCurrent = assignedIdentityCurrent(ctx, input, authority, previous, retiredAgentIds);
  await assertCurrent();
  return {
    verifyRoster,
    restore: keptFiles.length === 0 ? assertCurrent : () => restoreTargetWorkspaceIdentities(
      { ...capture, files: keptFiles }, slug, ids, resolveOpenClawStateDir(),
      { custody: capture, assertCurrent, privateWorkspaces: privateProjectWorkspaceAgentIds(previous) },
    ),
    detachRetired: async () => {
      const current = new Set(userAgentIdsInRoster(await freshRosterConfig(ctx), slug));
      await detachAgentsInBatches(ctx, slug, retiredAgentIds.filter(agentId => current.has(agentId)), assertCurrent);
      await assertCurrent();
    },
    complete: async () => { await assertCurrent(); await removeActivationManifest(OPENCLAW_DIR, slug); },
  };
}

async function replayAssignedWorkspaceIdentity(ctx: BrokerCtx, input: AssignedWorkspaceIdentityInput, state: AssignedWorkspaceIdentityReplayState): Promise<AssignedWorkspaceIdentityReplay> {
  const replay = await replayRetiredSharedProjectIdentities(ctx, input, state);
  if (replay) return replay;
  const { authority, previous, missing, ids, verifyRoster } = state;
  const retained = await retainAssignedIdentityCapture(ctx, input, { authority, previous, missing });
  const assertCurrent = assignedIdentityCurrent(ctx, input, authority, retained);
  await assertCurrent();
  return { verifyRoster, restore: () => restoreTargetWorkspaceIdentities(retained.targetWorkspaceIdentities!, input.snapshot.slug, ids, resolveOpenClawStateDir(), { custody: retained.targetWorkspaceIdentities!, assertCurrent, privateWorkspaces: privateProjectWorkspaceAgentIds(retained) }),
    complete: async () => { await assertCurrent(); await removeActivationManifest(OPENCLAW_DIR, input.snapshot.slug); } };
}

async function assignedWorkspaceIdentityRestore(ctx: BrokerCtx, input: Omit<AssignedWorkspaceIdentityInput, "brokerSnapshot"> & { brokerSnapshot: FleetBrokerUserSnapshot | null }): Promise<AssignedWorkspaceIdentityReplay | undefined> {
  if (ctx.isIsolatedGateway() || input.callOpts?.beforeRuntimePublish || input.brokerSnapshot?.status !== "complete") return undefined;
  const scoped = { ...input, brokerSnapshot: input.brokerSnapshot };
  const authority = await readAssignedWorkspaceIdentityAuthority(ctx, scoped);
  const ids = [String(input.agentEntry.id), ...input.projectAgentEntries.map(agent => String(agent.id))];
  const previous = await optionalAssignedIdentityManifest(input.snapshot.slug), capture = previous?.targetWorkspaceIdentities;
  const relocationSlug = previous === null ? input.snapshot.slug : undefined;
  const { missing, relocating } = input.callOpts?.migrationId ? { missing: ids, relocating: [] }
    : inspectAssignedIdentityAgents(await freshRosterConfig(ctx), [input.agentEntry, ...input.projectAgentEntries], relocationSlug);
  const verifyRoster = (current: unknown) => verifyAssignedIdentityRelocations(current, relocating, input.snapshot.slug);
  if (capture) assertAssignedCaptureBinding(capture, authority);
  const sameMount = assignedCaptureIsCurrentMount(capture, authority.custody);
  if (!input.callOpts?.migrationId && missing.length === 0 && !sameMount) {
    const assertCurrent = assignedIdentityCurrent(ctx, scoped, authority, previous);
    return { restore: assertCurrent, verifyRoster, complete: async () => { await assertCurrent(); if (previous) await removeActivationManifest(OPENCLAW_DIR, input.snapshot.slug); } };
  }
  return replayAssignedWorkspaceIdentity(ctx, scoped, { authority, previous, sameMount, ids, missing, verifyRoster });
}

async function prepareAssignedUserRuntimePublication(callOpts: AddUserConfigPatchOptions, assigned: Awaited<ReturnType<typeof assignedWorkspaceIdentityRestore>>): Promise<void> {
  await prepareUserRuntimePublication({ ...callOpts, beforeRuntimePublish: assigned?.restore ?? callOpts?.beforeRuntimePublish });
}

async function completeAssignedWorkspaceIdentity(assigned: Awaited<ReturnType<typeof assignedWorkspaceIdentityRestore>>): Promise<void> {
  await assigned?.complete();
}

type BrokerUserMountConfig = {
  snapshot: UserSnapshot;
  isolatedGateway: boolean;
  evictionSlugs: string[];
  brokerSnapshot: FleetBrokerUserSnapshot;
  projectAgents: NonNullable<UserSnapshot["projectAgents"]>;
  identity: ReturnType<typeof resolveDefaultAgentIdentity>;
  defaultAgentModelDefaults: Record<string, object> | null;
  agentEntry: ReturnType<typeof buildDefaultAgentEntry>;
  userAgentEntries: readonly unknown[];
  accountId: string;
  accountEntry: Awaited<ReturnType<typeof requiredDefaultAgentMattermostAccount>>;
  projectAccounts: ReturnType<typeof buildProjectAgentAccounts>;
  bindings: ReturnType<typeof buildUserBindings>;
  normalizeAccountEndpoints: boolean;
  enableMattermost?: boolean;
  preserveEffectivePreferences?: boolean;
};

function brokerUserMountReplacePaths(current: unknown, { snapshot, isolatedGateway, evictionSlugs }: BrokerUserMountConfig): string[] {
  return [...new Set([
    ...userConfigAgentRosterReplacePaths(current, snapshot.slug, [SAFE_DEFAULT_AGENT_ID]),
    ...evictionSlugs.flatMap(slug => userConfigAgentRosterReplacePaths(current, slug)),
    ...(isolatedGateway ? [] : [PLATFORM_MODEL_POLICY_ALLOW_PATH]),
    ...(!isolatedGateway && !userModelCredentialsActive(snapshot) ? userSecurityProjectionReplacePaths(current) : []),
  ])];
}

export function composeBrokerUserMountConfig(current: unknown, input: BrokerUserMountConfig) {
  const {
    snapshot, isolatedGateway, evictionSlugs, brokerSnapshot, projectAgents, identity, defaultAgentModelDefaults,
    agentEntry, userAgentEntries, accountId, accountEntry, projectAccounts, bindings, normalizeAccountEndpoints,
  } = input;
  const ownerMmUserId = brokerUserMattermostUserId(brokerSnapshot, snapshot);
  const ownedAgents = isolatedGateway
    ? [agentEntry, ...buildUserProjectAgents(brokerSnapshot, projectAgents, identity, { ownerMmUserId, isolatedGateway, currentConfig: current })]
    : userAgentEntries;
  const currentCfg = current as { bindings?: Array<{ agentId?: unknown }> };
  const currentBindings = Array.isArray(currentCfg.bindings) ? currentCfg.bindings : [];
  const roster = userGatewayAgentRoster(current, snapshot.slug, ownedAgents, isolatedGateway);
  const projectedRoster = input.preserveEffectivePreferences
    ? roster.map(agent => preserveEffectiveAgentPreferences(current, agent, snapshot.slug)) : roster;
  const ownerCommands = isolatedGateway ? userOwnerCommandsPatch(current, snapshot.slug, ownerMmUserId) : undefined;
  const mountPatch = {
    ...(ownerCommands ? { commands: ownerCommands } : {}),
    agents: {
      ownership: "explicit",
      defaults: userAgentDefaults(current, defaultAgentModelDefaults, isolatedGateway),
      ...userAgentRosterPatch(current, snapshot.slug, rebindPlatformEmbeddingRefs(projectedRoster)),
    },
    bindings: mergeUserBindings(currentBindings, [snapshot.slug, ...evictionSlugs], bindings),
    channels: {
      mattermost: {
        ...(input.enableMattermost ? { enabled: true } : {}),
        accounts: brokerUserMountAccountsPatch(current, {
          slug: snapshot.slug, evictionSlugs, brokerSnapshot, accountId, accountEntry, projectAccounts, normalizeAccountEndpoints,
        }),
      },
    },
  };
  return { patch: projectMountPolicy(current, mountPatch, snapshotWithResolvedPolicy(snapshot, brokerSnapshot), isolatedGateway), replacePaths: brokerUserMountReplacePaths(current, input) };
}

function prepareBrokerNativeMountProjection(snapshot: UserSnapshot, brokerSnapshot: FleetBrokerUserSnapshot) {
  if (snapshot.uid !== brokerSnapshot.uid || snapshot.slug !== brokerSnapshot.slug || snapshot.gatewayId !== brokerSnapshot.gatewayId ||
      brokerSnapshot.status !== "complete" || brokerSnapshot.runtimeReset ||
      brokerSnapshot.restoreAuthority || !brokerSnapshot.coachToken) {
    throw new Error("Native configuration has no complete matching owner projection");
  }
  const projectAgents = brokerProjectAgents(brokerSnapshot);
  const identity = resolveDefaultAgentIdentity(brokerSnapshot.coachIdentity, DEFAULT_AGENT);
  const ownerMmUserId = brokerUserMattermostUserId(brokerSnapshot, snapshot);
  const agentProjects = activeAgentProjectIds(projectAgents);
  const accountId = `${snapshot.slug}-coach`;
  const accountEntry = buildMattermostAccounts([{
    uid: snapshot.uid, slug: snapshot.slug, customerMmUserId: ownerMmUserId, channels: brokerSnapshot.channels, agentProjects,
  }], new Map([[snapshot.uid, brokerSnapshot.coachToken]]))[accountId];
  if (!accountEntry) throw new Error("Held Native source broker projection is missing the owner Mattermost account");
  const policySnapshot = snapshotWithResolvedPolicy(snapshot, brokerSnapshot);
  const modelSelection = initialDefaultAgentModelSelection(policySnapshot);
  const input: BrokerUserMountConfig = {
    snapshot, brokerSnapshot, projectAgents, identity, accountId, accountEntry,
    isolatedGateway: true, evictionSlugs: [], userAgentEntries: [],
    defaultAgentModelDefaults: platformModelDefaults(modelSelection),
    agentEntry: buildDefaultAgentEntry(policySnapshot, {
      agentId: `octogee-${snapshot.slug}-coach`, identity, customerMmUserId: ownerMmUserId, isolatedGateway: true, modelSelection,
    }),
    projectAccounts: buildProjectAgentAccounts(snapshot.slug, projectAgents, ownerMmUserId),
    bindings: buildUserBindings([{ slug: snapshot.slug, channels: brokerSnapshot.channels, agentProjects }]),
    normalizeAccountEndpoints: false,
  };
  return (current: unknown) => composeBrokerUserMountConfig(current, input);
}

export function prepareHeldBrokerNativeMountProjection(snapshot: UserSnapshot, brokerSnapshot: FleetBrokerUserSnapshot) {
  if (brokerSnapshot.runtimeMutationFenced !== true) throw new Error("Held Native source has no fenced owner projection");
  return prepareBrokerNativeMountProjection(snapshot, brokerSnapshot);
}

export function prepareHeldBrokerNativeProjectionFromSnapshot(snapshot: FleetBrokerUserSnapshot) {
  return prepareHeldBrokerNativeMountProjection(toUserSnapshot(snapshot), snapshot);
}

async function restoreBrokerUserConfigPreferences(
  ctx: BrokerCtx,
  slug: string,
  agentIds: readonly string[],
  opts: NonNullable<AddUserConfigPatchOptions>,
  isolatedGateway: boolean,
): Promise<void> {
  const commit = opts.expectedSystemConfigCommit;
  if (!commit) return;
  const configPath = OPENCLAW_CONFIG;
  const accepted = readDurableConfigForProjection(slug, commit, OPENCLAW_DIR, {
    retainCheckout: isolatedGateway, heldRebuild: isolatedGateway && opts.freshRuntimeStores === true,
  });
  const desired = portableAgentPreferenceConfig(accepted, agentIds, isolatedGateway);
  const contents = await fsp.readFile(configPath, "utf8");
  const baseline = asRecord(JSON.parse(contents));
  if (!baseline) throw new Error("Target runtime config baseline is invalid");
  const project = await projectDurableConfig(desired, baseline, agentIds,
    (config) => validatePrivateConfigCandidate(OPENCLAW_DIR, config), isolatedGateway);
  opts.signal?.throwIfAborted();
  const patch = projectedPreferencePatch(baseline, project.config, agentIds, isolatedGateway);
  await applyConfigPatch({
    buildPatch: () => {
      if (fs.readFileSync(configPath, "utf8") !== contents) throw new Error("Target runtime config changed during projection");
      if (readDurableSystemConfigHeadForSlug(slug) !== commit) throw new Error("Durable system config revision changed");
      return patch;
    },
    logPrefix: `[config-projection:${slug}]`,
  }, {
    rpc: convergedConfigRpc(ctx),
    cache: ctx.configCache,
    signal: opts.signal,
  });
  const applied = asRecord(JSON.parse(await fsp.readFile(configPath, "utf8")));
  if (!applied ||
      Object.keys(projectedPreferencePatch(applied, project.config, agentIds, isolatedGateway)).length > 0) {
    throw new Error("Target runtime did not retain the projected preferences");
  }
  if (isolatedGateway && opts.freshRuntimeStores && !nativeWorkspaceBootstrapDisabled(applied)) {
    throw new Error("Target runtime did not retain pinned workspace bootstrap policy");
  }
  if (isolatedGateway) recordDurableConfigProjection(OPENCLAW_DIR, slug, commit, agentIds, { config: applied, omissions: project.skipped });
  if (!isolatedGateway && opts.migrationId) {
    recordConfigRestoreOmissions(OPENCLAW_DIR, opts.migrationId, slug, commit, project.skipped);
  }
  opts.reportConfigProjection?.(project.skipped);
}

function requiredRestoreMountToken(
  snapshot: UserSnapshot, brokerSnapshot: FleetBrokerUserSnapshot, mmUpdate: MmUpdate | null, callOpts: AddUserConfigPatchOptions,
): string {
  if (callOpts?.expectedSystemConfigCommit &&
      (!brokerSnapshot.restoreAuthority || brokerSnapshot.runtimeMutationFenced !== true ||
       brokerSnapshot.restoreAuthority.phase !== "dispatched" || brokerSnapshot.restoreAuthority.slug !== snapshot.slug)) {
    throw new Error("Config projection requires a dispatched and fenced restore");
  }
  const defaultAgentPat = coachToken(mmUpdate, brokerSnapshot);
  if (!defaultAgentPat) {
    throw new Error(`[add:${snapshot.slug}] agent PAT unavailable from fleet broker`);
  }
  return defaultAgentPat;
}

function nativeWorkspaceBootstrapDisabled(config: unknown): boolean {
  return asRecord(asRecord(asRecord(config)?.agents)?.defaults)?.skipBootstrap === true;
}

async function disableHeldNativeWorkspaceBootstrap(ctx: BrokerCtx, signal?: AbortSignal): Promise<void> {
  await applyConfigPatch({
    buildPatch: (current) => nativeWorkspaceBootstrapDisabled(current) ? {} : { agents: { defaults: { skipBootstrap: true } } },
    logPrefix: "[restore] pinned workspace bootstrap policy",
  }, { rpc: convergedConfigRpc(ctx), cache: ctx.configCache, signal });
  if (!nativeWorkspaceBootstrapDisabled(await freshRosterConfig(ctx))) {
    throw new Error("Target Native did not apply pinned workspace bootstrap policy");
  }
}

async function prepareFreshBrokerMount(
  ctx: BrokerCtx, brokerSnapshot: FleetBrokerUserSnapshot, callOpts: AddUserConfigPatchOptions,
  { brokerAgentIds, isolatedGateway }: { brokerAgentIds: string[]; isolatedGateway: boolean },
) {
  if (!callOpts?.freshRuntimeStores || !brokerSnapshot.restoreAuthority) return undefined;
  const fresh = await prepareFreshRuntimeUserAgentAnchors({
    stateDir: resolveOpenClawStateDir(), authority: brokerSnapshot.restoreAuthority,
    agentIds: brokerAgentIds, isolated: isolatedGateway, broker: ctx.client,
  });
  if (isolatedGateway && ctx.isIsolatedGateway()) await disableHeldNativeWorkspaceBootstrap(ctx, callOpts.signal);
  return fresh;
}

function configureMountEffects(input: BrokerUserMountConfig, fresh: boolean): BrokerUserMountConfig {
  if (fresh) {
    const accountEntry = { ...input.accountEntry, enabled: false };
    return {
      ...input,
      enableMattermost: false,
      preserveEffectivePreferences: false,
      accountEntry,
      projectAccounts: Object.fromEntries(Object.entries(input.projectAccounts).map(
        ([key, value]) => [key, { ...value, enabled: false }],
      )),
    };
  }
  return { ...input, enableMattermost: input.isolatedGateway,
    preserveEffectivePreferences: input.isolatedGateway && hasDurableConfigProjection(OPENCLAW_DIR, input.snapshot.slug) };
}

async function applyAddUserConfigPatch(
  ctx: BrokerCtx,
  snapshot: UserSnapshot,
  mmUpdate: MmUpdate | null,
  callOpts: AddUserConfigPatchOptions,
): Promise<{ elapsedMs: number; appliedFingerprint?: string }> {
  let evictionSlugs = evictionSlugsExcept(snapshot.slug, callOpts?.evictionBatch);
  const isolatedGateway = isConfiguredGatewayUser(snapshot.slug);
  const brokerSnapshot = await snapshotForUidWithProjectMembershipIsolation(ctx, snapshot.uid);
  if (!brokerSnapshot) throw new Error(`User snapshot unavailable for ${snapshot.slug}`);
  const defaultAgentPat = requiredRestoreMountToken(snapshot, brokerSnapshot, mmUpdate, callOpts);
  const projectAgents = brokerProjectAgents(brokerSnapshot, callOpts?.withoutProjectIds);
  await prepareBrokerProjectWorkspaces(ctx, brokerSnapshot, projectAgents, callOpts ?? {});
  const channels = brokerSnapshot.channels;
  const identity = resolveDefaultAgentIdentity(brokerSnapshot.coachIdentity, DEFAULT_AGENT);
  const accountsMap = buildMattermostAccounts(
    [
      {
        uid: snapshot.uid,
        slug: snapshot.slug,
        customerMmUserId: brokerUserMattermostUserId(brokerSnapshot, snapshot),
        channels,
        agentProjects: activeAgentProjectIds(projectAgents),
      },
    ],
    new Map([[snapshot.uid, defaultAgentPat]]),
    (m) => ctx.log(m),
  );
  const accountId = `${snapshot.slug}-coach`;
  const accountEntry = await requiredDefaultAgentMattermostAccount(ctx, snapshot.slug, accountsMap[accountId]);
  const agentId = `octogee-${snapshot.slug}-coach`;
  const policySnapshot = snapshotWithResolvedPolicy(snapshot, brokerSnapshot);
  const defaultAgentModelSelection = initialDefaultAgentModelSelection(policySnapshot);
  const defaultAgentModelDefaults = platformModelDefaults(defaultAgentModelSelection);
  const agentEntry = buildDefaultAgentEntry(policySnapshot, {
    agentId,
    identity,
    customerMmUserId: brokerUserMattermostUserId(brokerSnapshot, snapshot),
    isolatedGateway,
    modelSelection: defaultAgentModelSelection,
  });
  const projectAgentEntries = buildUserProjectAgents(brokerSnapshot, projectAgents, identity,
    { ownerMmUserId: brokerUserMattermostUserId(brokerSnapshot, snapshot), isolatedGateway });
  await initializeGithubProjectAgentWorkspaces(snapshot.slug, projectAgentEntries);
  const brokerAgentIds = [agentId, ...agentIdsFromEntries(projectAgentEntries)];
  const freshStores = await prepareFreshBrokerMount(ctx, brokerSnapshot, callOpts, { brokerAgentIds, isolatedGateway });
  await Promise.all(
    brokerAgentIds.map((id) => fsp.mkdir(path.join(AGENTS_DIR, id, "agent"), { recursive: true })),
  );
  evictionSlugs = await stillEvictedSlugs(
    snapshot.slug,
    evictionSlugs,
    callOpts?.currentEvictionBatch,
  );
  const secretMaterial = ctx.pendingRuntimeSecrets.get(snapshot.slug) ?? createSecretMaterialLedger();
  ctx.pendingRuntimeSecrets.set(snapshot.slug, secretMaterial);
  secretMaterial.noteIf(
    (await writeMountAccountSecrets(snapshot.slug, accountId, defaultAgentPat, projectAgents, evictionSlugs)).changed,
    "Mattermost account secrets file changed",
  );
  const projectAccounts = buildProjectAgentAccounts(
    snapshot.slug,
    projectAgents,
    brokerUserMattermostUserId(brokerSnapshot, snapshot),
  );
  const bindings = buildUserBindings([
    {
      slug: snapshot.slug,
      channels,
      agentProjects: activeAgentProjectIds(projectAgents),
    },
  ]);
  let routingActivationRequired = mattermostRoutingActivationPending(OPENCLAW_DIR);
  const routingActivationReason = `[add:${snapshot.slug}] account-level Mattermost binding changed`;
  const userAgentEntries = [agentEntry, ...projectAgentEntries];
  const accountTokens = Object.fromEntries([[accountId, defaultAgentPat], ...projectAgents.map(agent => [`${snapshot.slug}-proj-${agent.projectId}`, agent.token])]);
  const assignedIdentity = await assignedWorkspaceIdentityRestore(ctx, { snapshot, brokerSnapshot, agentEntry, projectAgentEntries, accountEntry, projectAccounts, accountTokens, bindings, callOpts });
  await callOpts?.brokerProfilesReady;
  const sharedAnchors = freshStores ? undefined : await prepareUserSharedAnchors(ctx, {
    uid: snapshot.uid, slug: snapshot.slug, agentIds: brokerAgentIds, archivedAgentIds: archivedProjectAgentIds(brokerSnapshot),
  });
  await reconcileUserRosterAgents(
    ctx,
    snapshot.slug,
    evictionSlugs,
    brokerAgentIds,
    { agentEntries: userAgentEntries, assignedIdentity, archivedAgentIds: archivedProjectAgentIds(brokerSnapshot) },
  );
  await sharedAnchors?.report();
  await materializeUserBrokerProfiles(brokerAgentIds, snapshot.slug, ctx.log, secretMaterial);
  const { accountIds: affectedAccountIds, baseline: routingActivationBaseline } = await captureRoutingActivationBaseline(ctx, accountId, projectAccounts);
  const pendingProjectAccountIds = pendingProjectActivationAccountIds(snapshot.slug, projectAgents);
  if (!freshStores) {
    routingActivationRequired = markPendingProjectActivations(routingActivationReason, pendingProjectAccountIds, routingActivationBaseline)
      || routingActivationRequired;
  }
  await prepareAssignedUserRuntimePublication(callOpts, assignedIdentity);
  const mountConfig = configureMountEffects({
    snapshot, isolatedGateway, evictionSlugs, brokerSnapshot, projectAgents, identity, defaultAgentModelDefaults,
    agentEntry, userAgentEntries, accountId, accountEntry, projectAccounts, bindings,
    normalizeAccountEndpoints: !ctx.isIsolatedGateway(),
  }, Boolean(freshStores));
  const startedAt = Date.now();
  let configBefore: unknown;
  const configPatch = await applyConfigPatch(
    {
      buildPatch: (current) => {
        assignedIdentity?.verifyRoster(current);
        configBefore = current;
        const currentCfg = current as { bindings?: Array<{ agentId?: unknown }> };
        const currentBindings = Array.isArray(currentCfg.bindings) ? currentCfg.bindings : [];
        const missingAccountIds = mattermostAccountBindingsNeedingActivation(
          currentBindings,
          bindings,
        );
        if (!freshStores && missingAccountIds.length > 0) {
          markMattermostRoutingActivationPending(
            OPENCLAW_DIR,
            routingActivationReason,
            missingAccountIds,
            routingActivationBaseline,
          );
          routingActivationRequired = true;
        }
        return composeBrokerUserMountConfig(current, mountConfig).patch;
      },
      buildReplacePaths: (current) => brokerUserMountReplacePaths(current, mountConfig),
      logPrefix: `[add:${snapshot.slug}]`,
    },
    {
      rpc: convergedConfigRpc(ctx),
      cache: ctx.configCache,
      totalDeadlineMs: CONFIG_PATCH_DEADLINE_MS,
      signal: callOpts?.signal,
    },
  );
  await settleMountEffects(ctx, {
    callOpts, snapshot, brokerAgentIds, isolatedGateway, freshStores, configBefore, configPatch,
    secretMaterial, projectAgents, channels, routingActivationBaseline, affectedAccountIds, routingActivationRequired,
    routingActivationReason, evictionSlugs, pendingProjectAccountIds,
  });
  for (const slug of evictionSlugs) ctx.configRemovedForEviction.add(slug);
  await completeAssignedWorkspaceIdentity(assignedIdentity);
  return {
    elapsedMs: Date.now() - startedAt,
    appliedFingerprint: snapshotConfigFingerprint(brokerSnapshot),
  };
}

async function settleMountEffects(ctx: BrokerCtx, input: {
  callOpts: AddUserConfigPatchOptions;
  snapshot: UserSnapshot;
  brokerAgentIds: string[];
  isolatedGateway: boolean;
  freshStores?: Awaited<ReturnType<typeof prepareFreshBrokerMount>>;
  configBefore: unknown;
  configPatch: Awaited<ReturnType<typeof applyConfigPatch>>;
  secretMaterial: SecretMaterialLedger;
  projectAgents: NonNullable<UserSnapshot["projectAgents"]>;
  channels: UserSnapshot["channels"];
  routingActivationBaseline: Readonly<Record<string, number>>;
  affectedAccountIds: Awaited<ReturnType<typeof captureRoutingActivationBaseline>>["accountIds"];
  routingActivationRequired: boolean;
  routingActivationReason: string;
  evictionSlugs: string[];
  pendingProjectAccountIds: ReturnType<typeof pendingProjectActivationAccountIds>;
}): Promise<void> {
  const {
    callOpts, snapshot, brokerAgentIds, isolatedGateway, freshStores, configBefore, configPatch,
    secretMaterial, projectAgents, channels, routingActivationBaseline, affectedAccountIds, routingActivationRequired,
    routingActivationReason, evictionSlugs, pendingProjectAccountIds,
  } = input;
  if (callOpts?.expectedSystemConfigCommit) {
    await restoreBrokerUserConfigPreferences(ctx, snapshot.slug, brokerAgentIds, callOpts, isolatedGateway);
  }
  await freshStores?.report();
  const mountSecretReasons = await mountPatchSecretMaterialReasons(ctx, configBefore, configPatch.noop === true);
  secretMaterial.note(mountSecretReasons);
  if (!freshStores) await settleProjectAgentActivations(ctx, {
    snapshot, projectAgents, channels, baseline: routingActivationBaseline,
    secretMaterial, signal: callOpts?.signal,
    hotReloadSecretCheck: {
      slug: snapshot.slug,
      agentIds: brokerAgentIds,
      accountIds: affectedAccountIds,
      configReloadedSecrets: configPatch.noop !== true && mountSecretReasons.length > 0,
      awaitConfigRevision: true,
    },
    activate: () => activateMattermostRoutingAfterConfigPatch(ctx.rpc, OPENCLAW_DIR, ctx.log, {
      accountIds: affectedAccountIds,
      baseline: routingActivationBaseline,
      configNoop: configPatch.noop === true,
      required: routingActivationRequired,
      reason: routingActivationReason,
      currentSlug: snapshot.slug,
      evictionSlugs,
      restartAccountIds: pendingProjectAccountIds,
    }),
  });
}

async function settleProjectAgentActivations(
  ctx: BrokerCtx,
  input: {
    snapshot: UserSnapshot;
    projectAgents: NonNullable<UserSnapshot["projectAgents"]>;
    channels: UserSnapshot["channels"];
    baseline: Readonly<Record<string, number>>;
    secretMaterial: SecretMaterialLedger;
    signal?: AbortSignal;
    hotReloadSecretCheck?: HotReloadSecretCheck;
    activate(): Promise<void>;
  },
): Promise<void> {
  const errors: unknown[] = [];
  await reloadRuntimeSecretsIfChanged(ctx, `[add:${input.snapshot.slug}]`, input.secretMaterial, input.signal, input.hotReloadSecretCheck);
  if (ctx.pendingRuntimeSecrets.get(input.snapshot.slug) === input.secretMaterial) {
    ctx.pendingRuntimeSecrets.delete(input.snapshot.slug);
  }
  try {
    await input.activate();
  } catch (error) {
    errors.push(error);
  }
  try {
    await reportProjectAgentReadiness({
      rpc: ctx.rpc, report: (uid, projects) => ctx.client.reportProjectAgentReadiness(uid, projects),
      uid: input.snapshot.uid, slug: input.snapshot.slug, projectAgents: input.projectAgents,
      channels: input.channels, baseline: input.baseline,
    });
  } catch (error) {
    errors.push(error);
  }
  if (errors.length > 0) {
    const details = errors.map((error) => error instanceof Error ? error.message : String(error)).join("; ");
    throw new AggregateError(errors, `Project Agent runtime activation did not complete: ${details}`);
  }
}

async function reconcileConfiguredUserProjectAgents(
  ctx: BrokerCtx,
  snapshot: UserSnapshot,
  options: { withoutProjectIds?: readonly string[]; signal?: AbortSignal } = {},
): Promise<{ elapsedMs: number; appliedFingerprint?: string }> {
  const startedAt = Date.now();
  const brokerSnapshot = await snapshotForUidWithProjectMembershipIsolation(ctx, snapshot.uid);
  if (!brokerSnapshot) throw new Error(`Project Agent snapshot unavailable for ${snapshot.slug}`);
  const preparedProjectAgents = brokerProjectAgents(brokerSnapshot, options.withoutProjectIds);
  await prepareBrokerProjectWorkspaces(ctx, brokerSnapshot, preparedProjectAgents, options);
  const current = await freshRosterConfig(ctx);
  const pendingProjectIds = new Set(options.withoutProjectIds);
  const pendingAgentIds = new Set([...pendingProjectIds].map(id => projectAgentId(snapshot.slug, id)));
  const existingAgentIds = new Set(userAgentIdsInRoster(current, snapshot.slug));
  const projectAgents = brokerProjectAgents(brokerSnapshot).filter(agent =>
    !pendingProjectIds.has(agent.projectId) || existingAgentIds.has(projectAgentId(snapshot.slug, agent.projectId)));
  const appliedFingerprint = pendingProjectIds.size === 0 ? snapshotConfigFingerprint(brokerSnapshot) : undefined;
  const managedProjectIds = configuredUserManagedProjectIds(readOpenClawConfig(), snapshot.slug,
    (brokerSnapshot.projectAgents ?? []).map((agent) => agent.projectId));
  if (managedProjectIds.length === 0) {
    if (Object.keys(configuredUserWorkspacePatch(current, snapshot.slug, brokerSnapshot.customerMmUserId, brokerSnapshot.channels)).length > 0) {
      await applyConfigPatch({
        buildPatch: (latest) => configuredUserWorkspacePatch(latest, snapshot.slug, brokerSnapshot.customerMmUserId, brokerSnapshot.channels),
        buildReplacePaths: (latest) => configuredUserWorkspacePatch(latest, snapshot.slug, brokerSnapshot.customerMmUserId, brokerSnapshot.channels).bindings ? ["bindings"] : [],
        logPrefix: `[project-agents:${snapshot.slug}]`,
      }, { rpc: convergedConfigRpc(ctx), cache: ctx.configCache, totalDeadlineMs: CONFIG_PATCH_DEADLINE_MS, signal: options.signal });
    }
    return { elapsedMs: Date.now() - startedAt, appliedFingerprint };
  }
  const identity = resolveDefaultAgentIdentity(brokerSnapshot.coachIdentity, DEFAULT_AGENT);
  const projectAgentEntries = buildUserProjectAgents(brokerSnapshot, projectAgents, identity, { ownerMmUserId: brokerSnapshot.customerMmUserId, isolatedGateway: true, currentConfig: current });
  const projectAccounts = buildProjectAgentAccounts(snapshot.slug, projectAgents, brokerSnapshot.customerMmUserId);
  const patchInput = {
    slug: snapshot.slug, managedProjectIds, projectAgentEntries, projectAccounts, channels: brokerSnapshot.channels,
    ownerMmUserId: brokerSnapshot.customerMmUserId,
    activationProjectIds: preparedProjectAgents.filter((agent) => agent.status === "provisioning" && agent.activationId).map((agent) => agent.projectId),
  };
  const logPrefix = `[project-agents:${snapshot.slug}]`;
  await initializeGithubProjectAgentWorkspaces(snapshot.slug, projectAgentEntries);
  const { retiredAgentIds } = configuredUserProjectAgentPatch(current, patchInput);
  await ensureUserRosterAgents(ctx, projectAgentEntries.filter(entry => !pendingAgentIds.has(String(entry.id))), logPrefix);
  const agentIds = agentIdsFromEntries(projectAgentEntries);
  await Promise.all(agentIds.map((id) => fsp.mkdir(path.join(AGENTS_DIR, id, "agent"), { recursive: true })));
  const secretMaterial = ctx.pendingRuntimeSecrets.get(snapshot.slug) ?? createSecretMaterialLedger();
  ctx.pendingRuntimeSecrets.set(snapshot.slug, secretMaterial);
  await materializeUserBrokerProfiles(agentIds, snapshot.slug, ctx.log, secretMaterial);
  const projectSecrets = mattermostProjectAccountSecretChange(snapshot.slug, projectAgents);
  const setSecrets = await updateMattermostAccountSecrets(OPENCLAW_DIR, { set: projectSecrets.set });
  secretMaterial.noteIf(setSecrets.changed, "Mattermost account secrets file changed");
  const pendingAccountIds = pendingProjectActivationAccountIds(snapshot.slug, preparedProjectAgents);
  const baseline = pendingAccountIds.length > 0
    ? await captureMattermostRoutingActivationBaseline(ctx.rpc, pendingAccountIds)
    : {};
  let configBefore: unknown;
  const configPatch = await applyConfigPatch({
    buildPatch: (current) => {
      configBefore = current;
      return configuredUserProjectAgentPatch(current, { ...patchInput, projectAgentEntries: buildUserProjectAgents(brokerSnapshot, projectAgents, identity, { ownerMmUserId: brokerSnapshot.customerMmUserId, isolatedGateway: true, currentConfig: current }) }).patch;
    },
    buildReplacePaths: (current) => configuredUserProjectAgentPatch(current, patchInput).replacePaths,
    logPrefix,
  }, { rpc: convergedConfigRpc(ctx), cache: ctx.configCache, totalDeadlineMs: CONFIG_PATCH_DEADLINE_MS, signal: options.signal });
  secretMaterial.note(
    await mountPatchSecretMaterialReasons(ctx, configBefore, configPatch.noop === true),
  );
  const retiredAccountIds = managedProjectIds.map((projectId) => `${snapshot.slug}-proj-${projectId}`)
    .filter((accountId) => !projectAccounts[accountId]);
  for (const accountId of retiredAccountIds) await ctx.rpc.channelsStop({ channel: "mattermost", accountId });
  const removedSecrets = await updateMattermostAccountSecrets(OPENCLAW_DIR, { remove: [...new Set([...projectSecrets.remove, ...retiredAccountIds])] });
  secretMaterial.noteIf(removedSecrets.changed, "Mattermost account secrets file changed");
  await releaseAgentsAndInvalidateCache(ctx, retiredAgentIds, logPrefix, { purgeStore: true, archivedAgentIds: archivedProjectAgentIds(brokerSnapshot) });
  await settleProjectAgentActivations(ctx, {
    snapshot, projectAgents: preparedProjectAgents, channels: brokerSnapshot.channels, baseline, secretMaterial, signal: options.signal,
    activate: async () => {
      if (pendingAccountIds.length === 0) return;
      markMattermostRoutingActivationPending(OPENCLAW_DIR, logPrefix, pendingAccountIds, baseline);
      await activatePendingMattermostRouting(ctx.rpc, OPENCLAW_DIR, ctx.log, { restartAccountIds: pendingAccountIds });
    },
  });
  return { elapsedMs: Date.now() - startedAt, appliedFingerprint };
}

async function removeUserAccountsWhileStillEvicted(
  ctx: BrokerCtx,
  slug: string,
  slugs: readonly string[],
  currentEvictionBatch?: () => Promise<readonly string[]>,
): Promise<void> {
  const logPrefix = `[remove:${slug}]`;
  let batch = slugs;
  try {
    await applyConfigPatch(
      {
        buildPatch: (current) => buildRemoveUserAccountsPatch(current, batch),
        buildReplacePaths: (current) => [...new Set(
          batch.flatMap((batchSlug) => userConfigReplacePaths(current, batchSlug)),
        )],
        logPrefix,
        beforeRetry: currentEvictionBatch && (async () => {
          const stillEvicted = new Set(await currentEvictionBatch());
          const desiredAgain = batch.filter((batchSlug) => !stillEvicted.has(batchSlug));
          if (desiredAgain.length > 0) {
            ctx.log(`${logPrefix} ${desiredAgain.join(",")} desired on this gateway again — not removing on retry`);
          }
          batch = batch.filter((batchSlug) => stillEvicted.has(batchSlug));
          return batch.length > 0;
        }),
      },
      {
        rpc: convergedConfigRpc(ctx),
        cache: ctx.configCache,
        totalDeadlineMs: CONFIG_PATCH_DEADLINE_MS,
      },
    );
  } catch (err) {
    if (batch.length > 0) throw err;
  }
}

async function applyRemoveUserConfigPatch(
  ctx: BrokerCtx,
  slug: string,
  _agentId: string,
  evictionBatch?: readonly string[],
  currentEvictionBatch?: () => Promise<readonly string[]>,
): Promise<readonly string[]> {
  const slugs = [...new Set([slug, ...(evictionBatch ?? [])])];
  if (!ctx.configRemovedForEviction.has(slug)) {
    await deleteDepartingUserAgents(ctx, slugs, `[remove:${slug}]`);
    await removeUserAccountsWhileStillEvicted(ctx, slug, slugs, currentEvictionBatch);
    for (const batchSlug of slugs) ctx.configRemovedForEviction.add(batchSlug);
  }
  const remaining = currentEvictionBatch
    ? [...new Set(await currentEvictionBatch())].filter((batchSlug) => slugs.includes(batchSlug))
    : slugs;
  if (remaining.length > 0) {
    await stopStaleMattermostRoutingAccounts(ctx.rpc, {
      currentSlug: remaining[0]!,
      desiredAccountIds: [],
      evictionSlugs: remaining.slice(1),
    }, dlog);
    discardMattermostRoutingActivationForUsers(OPENCLAW_DIR, remaining);
  }
  await updateMattermostAccountSecrets(OPENCLAW_DIR, {
    remove: remaining.map((batchSlug) => `${batchSlug}-coach`),
    removePrefixes: remaining.map((batchSlug) => `${batchSlug}-proj-`),
  });
  ctx.configRemovedForEviction.delete(slug);
  return remaining;
}

async function waitForAccountHealthy(
  ctx: BrokerCtx,
  { slug, timeoutMs }: { slug: string; timeoutMs: number },
): Promise<boolean> {
  const accountId = `${slug}-coach`;
  const deadline = Date.now() + timeoutMs;
  let attempt = 0;
  while (Date.now() < deadline) {
    attempt++;
    try {
      const snapshot = (await ctx.rpc.channelsStatus()) as {
        channelAccounts?: { mattermost?: MattermostAccountStatus[] };
      };
      const entry = (snapshot.channelAccounts?.mattermost ?? []).find(
        (a) => a.accountId === accountId,
      );
      if (mattermostAccountReady(entry)) return true;
    } catch (err) {
      ctx.log(
        `[verify:${slug}] attempt=${attempt} channels.status threw: ${
          err instanceof Error ? err.message : String(err)
        }`,
      );
    }
    await new Promise<void>((r) => setTimeout(r, Math.min(2_000 * attempt, 5_000)));
  }
  return false;
}

async function logActivatedDefaultAgentModel(ctx: BrokerCtx, slug: string): Promise<void> {
  if (logLevel() !== "debug") return;
  try {
    const agentId = userDefaultAgentId(slug);
    const { config } = await ctx.rpc.configGet();
    const agent = (config as { agents?: { entries?: Record<string, { model?: unknown }> } }).agents?.entries?.[agentId];
    ctx.log(
      `[import:${slug}] post-activation agent model=${JSON.stringify(agent?.model ?? null)} (config-patch hot-reload)`,
    );
  } catch (err) {
    ctx.log(
      `[import:${slug}] post-activation agent model diagnostic unavailable: ${
        err instanceof Error ? err.message : String(err)
      }`,
    );
  }
}

async function quiesceUser(
  ctx: BrokerCtx,
  slug: string,
  timeoutMs: number,
  opts: { stopMattermost: boolean; schedulerMigrationId?: string; retainNonportable?: boolean } = { stopMattermost: true },
): Promise<{ drained: boolean; runningCount: number }> {
  const agentIds = agentIdsForMigration(slug);
  if (opts.stopMattermost) {
    await setUserChannelsRunning(ctx.rpc, slug, false);
  }
  const result = await quiesceUserSessionsBounded({
    rpc: ctx.rpc,
    slug,
    agentIds,
    stores: sessionPathsForMigration(slug).map(sessionStoreForPath),
    maxWaitMs: timeoutMs,
    abortAfterGrace: false,
    ...(opts.stopMattermost
      ? {
        schedulerMigrationId: opts.schedulerMigrationId,
        retainNonportable: opts.retainNonportable,
        graceMs: Math.min(MIGRATION_QUIESCE_GRACE_MS, timeoutMs),
        recheckMs: Math.min(MIGRATION_QUIESCE_STOP_RECHECK_MS, timeoutMs),
      }
      : { graceMs: Math.min(MIGRATION_QUIESCE_GRACE_MS, timeoutMs), abortAfterGrace: false }),
    log: dlog,
  });
  return { drained: result.drained, runningCount: result.runningCount };
}

function sessionPathsForMigration(slug: string): string[] {
  const stateDir = resolveOpenClawStateDir();
  if (isConfiguredGatewayUser(slug)) {
    const plan = configuredUserPortableStatePlan(OPENCLAW_CONFIG, stateDir);
    assertConfiguredUserPortableStatePlanOnDisk(stateDir, plan);
    return plan.sessionStorePaths.map((relativePath) =>
      path.join(stateDir, ...relativePath.split("/")));
  }
  return agentIdsForMigration(slug).map((agentId) =>
    path.join(stateDir, "agents", agentId, "sessions", "sessions.json"));
}


export function agentIdsForMigration(slug: string): string[] {
  const stateDir = resolveOpenClawStateDir();
  if (isConfiguredGatewayUser(slug)) {
    const plan = configuredUserPortableStatePlan(OPENCLAW_CONFIG, stateDir);
    assertConfiguredUserPortableStatePlanOnDisk(stateDir, plan);
    return plan.agentIds;
  }
  return sharedMigrationAgentIds(stateDir, slug);
}

interface AgentStateRelease {
  releaseAgents: (agentIds: readonly string[]) => Promise<void>;
  procRoot: string;
}

async function releaseAgentState(
  agentIds: readonly string[],
  release: AgentStateRelease,
  heldPathOptions: HeldPathOptions = {},
): Promise<string[]> {
  const stateDir = resolveOpenClawStateDir();
  const agentDirs = agentIds.map((agentId) => path.join(stateDir, "agents", agentId));
  await release.releaseAgents(agentIds);
  if (agentDirs.length > 0) await assertNotHeld(matchUnder(...agentDirs), release.procRoot, heldPathOptions);
  return agentDirs;
}

async function removeAgentDirs(agentDirs: readonly string[]): Promise<void> {
  const podUid = process.env.POD_UID;
  if (agentDirs.length && process.env.GATEWAY_CLASS === "shared") {
    if (!podUid) throw new Error("Shared agent store cleanup requires a pod identity");
    const owners = new Set(agentDirs.flatMap(directory => {
      const agent = parseAgentId(path.basename(directory));
      return agent.kind === "unknown" ? [] : [agent.username];
    }));
    const stateDir = resolveOpenClawStateDir();
    await Promise.all([...owners].map(slug => recordReleasedSharedRuntimeTenant(stateDir, podUid, slug)));
  }
  for (const agentDir of agentDirs) await fsp.rm(agentDir, { recursive: true, force: true });
}

async function listExportPaths(slug: string): Promise<Array<{ cwd: string; path: string }>> {
  const stateDir = resolveOpenClawStateDir();
  const builderPlan = isConfiguredGatewayUser(slug)
    ? configuredUserPortableStatePlan(OPENCLAW_CONFIG, stateDir)
    : null;
  if (builderPlan) assertConfiguredUserPortableStatePlanOnDisk(stateDir, builderPlan);
  if (!builderPlan && stateDir === OPENCLAW_DIR) return sharedMigrationExportPaths(stateDir, slug);
  const candidates = [
    ...(builderPlan
      ? builderPlan.paths
        .filter((item) => !isSafeDefaultAgentPortableStatePath(item.relativePath))
        .map((item) => ({ cwd: stateDir, path: item.relativePath }))
      : [
        ...agentIdsForMigration(slug).map((agentId) => ({
          cwd: stateDir,
          path: path.join("agents", agentId),
        })),
      ]),
    ...await userFileStatePaths(OPENCLAW_DIR, slug),
  ];
  const sources: Array<{ cwd: string; path: string }> = [];
  for (const c of candidates) {
    try {
      await fsp.access(path.join(c.cwd, c.path));
      sources.push(c);
    } catch {
      // Partial local state is valid.
    }
  }
  return sources;
}

async function prepareImportDir(
  ctx: GitKeyReleaseContext,
  slug: string,
  mode: UserStateImportMode,
  release: AgentStateRelease,
): Promise<string> {
  const stateDir = resolveOpenClawStateDir();
  const builderPlan = isConfiguredGatewayUser(slug)
    ? configuredUserPortableStatePlan(OPENCLAW_CONFIG, stateDir)
    : null;
  if (builderPlan) assertConfiguredUserPortableStatePlanOnDisk(stateDir, builderPlan);
  if (mode === "default" && !builderPlan) await giveUpGitKey(ctx, slug);
  const wipeState = mode !== "final" && !builderPlan;
  if (wipeState) await removeAgentDirs(await releaseAgentState(agentIdsForMigration(slug), release));
  const wipePaths = !wipeState ? [] : [
    path.join(OPENCLAW_DIR, "customers", slug),
    path.join(OPENCLAW_DIR, MIGRATION_ACTIVATION_DIR, slug),
  ];
  for (const p of wipePaths) {
    await fsp.rm(p, { recursive: true, force: true }).catch(() => undefined);
  }
  await fsp.mkdir(path.join(stateDir, "agents"), { recursive: true });
  if (builderPlan) {
    for (const relativeAgentDir of builderPlan.agentDirs) {
      await fsp.mkdir(path.join(stateDir, ...relativeAgentDir.split("/")), {
        recursive: true,
        mode: 0o700,
      });
    }
    assertConfiguredUserPortableStatePlanOnDisk(stateDir, builderPlan);
  } else if (mode !== "final") {
    await fsp.mkdir(path.join(stateDir, "agents", userDefaultAgentId(slug), "agent"), {
      recursive: true,
    });
  }
  await fsp.mkdir(CUSTOMERS_DIR, { recursive: true });
  await fsp.mkdir(CUSTOMER_KEYS_DIR, { recursive: true });
  return OPENCLAW_DIR;
}

async function prepareKeyImportDir(ctx: GitKeyReleaseContext, slug: string): Promise<string> {
  await giveUpGitKey(ctx, slug);
  await fsp.mkdir(CUSTOMER_KEYS_DIR, { recursive: true });
  return OPENCLAW_DIR;
}

async function targetMigrationIdentityCustody(ctx: BrokerCtx, slug: string, migrationId: string) {
  if (!migrationId) throw new Error("target migration authority is required");
  const current = await ctx.client.readAgentAnchors({ slug, migrationId });
  const gatewayId = process.env.GATEWAY_ID?.trim(), podUid = process.env.POD_UID?.trim();
  if (!gatewayId || !podUid || current.migration?.migrationId !== migrationId || !current.assignment?.uid || current.assignment.state !== "quiescing" ||
      current.assignment.epoch !== current.migration.sourceEpoch || !Number.isSafeInteger(current.migration.claimStartedAt) || current.migration.claimStartedAt <= 0) {
    throw new Error("Target migration authority changed");
  }
  return {
    custody: { migrationId, uid: current.assignment.uid, gatewayId, podUid },
    migration: current.migration,
    anchors: current.anchors,
    ...(current.sharedToShared === true ? { sharedToShared: true as const } : {}),
  };
}

async function restoreRetainedUserRoster(
  ctx: BrokerCtx, entries: readonly unknown[], opts: {
    slug: string; migrationId: string; signal?: AbortSignal;
    retainedSharedRoster?: readonly FleetBrokerAgentAnchor[]; assertSourceCurrent?: () => Promise<void>;
  },
): Promise<void> {
  const specs = rosterAgentSpecsFromEntries(entries);
  const authority = opts.retainedSharedRoster ? undefined : await targetMigrationIdentityCustody(ctx, opts.slug, opts.migrationId);
  const recorded = opts.retainedSharedRoster ?? authority?.anchors ?? [];
  const anchors = new Map(recorded.map(anchor => [anchor.agentId, anchor]));
  if (anchors.size !== recorded.length || anchors.size !== specs.length) {
    throw new Error("Retained roster does not match the current target migration authority");
  }
  const agents = specs.map(({ agentId, workspace }) => {
    const anchor = anchors.get(agentId);
    if (!anchor) throw new Error("Retained roster does not match the current target migration authority");
    return { agentId, name: agentId, workspace, storeId: anchor.storeId, schema: anchor.schema };
  });
  if (opts.assertSourceCurrent) await opts.assertSourceCurrent();
  else await Promise.all(agents.map(agent => fsp.mkdir(agent.workspace, { recursive: true })));
  opts.signal?.throwIfAborted();
  try {
    const startedAt = Date.now();
    await ctx.rpc.agentsRestoreMany({ agents });
    for (const agent of agents) ctx.confirmedActiveRosterAgents.add(agent.agentId);
    opts.signal?.throwIfAborted();
    await opts.assertSourceCurrent?.();
    if (authority && !isDeepStrictEqual(await targetMigrationIdentityCustody(ctx, opts.slug, opts.migrationId), authority)) {
      throw new Error("Retained roster migration authority changed after OpenClaw applied it");
    }
    opts.signal?.throwIfAborted();
    ctx.log(`[import:${opts.slug}] native retained-roster restore applied for ${agents.length} agents in ${Date.now() - startedAt}ms`);
  } finally {
    invalidateConfigCache(ctx);
  }
}

async function sourceMigrationIdentityCustody(ctx: BrokerCtx, slug: string, migrationId: string): Promise<MigrationSourceIdentityCustody> {
  const gatewayId = process.env.GATEWAY_ID ?? "", podUid = process.env.POD_UID ?? "";
  const uid = await ctx.client.uidForSlug(slug);
  const snapshot = uid ? await ctx.client.userSnapshot(uid) : null;
  const assignments = (await ctx.client.assignmentRoster()).filter(assignment => assignment.uid === uid);
  if (!uid || snapshot?.uid !== uid || snapshot.slug !== slug || snapshot.gatewayId !== gatewayId ||
      snapshot.status !== "complete" ||
      assignments.length !== 1 || !["serving", "quiescing"].includes(assignments[0].state)) {
    throw new Error("Source workspace identity requires its current assigned user");
  }
  const custody = { migrationId, uid, gatewayId, podUid, epoch: assignments[0].epoch };
  assertSourceIdentityCustody(custody, custody);
  return custody;
}

async function sourceIdentityForResume(ctx: BrokerCtx, manifest: Awaited<ReturnType<typeof readActivationManifest>>, opts: { resumeExistingSharedCustody?: boolean; migrationId?: string }): Promise<MigrationSourceIdentityCustody | undefined> {
  if (!opts.resumeExistingSharedCustody) return undefined;
  const custody = await sourceMigrationIdentityCustody(ctx, manifest.slug, opts.migrationId ?? "");
  if (manifest.sourceWorkspaceIdentities) {
    assertSourceIdentityCustody(manifest.sourceWorkspaceIdentities, custody);
    await captureSourceWorkspaceIdentities(manifest, resolveOpenClawStateDir(), custody);
  } else {
    const assignedCapture = assignedCaptureForSourceResume(manifest, custody);
    const current = await freshRosterConfig(ctx) as { agents?: { entries?: Record<string, Record<string, unknown>>; list?: Array<Record<string, unknown>> } };
    const roster: Array<Record<string, unknown>> = current.agents?.entries ? Object.entries(current.agents.entries).map(([id, agent]) => ({ ...agent, id })) : current.agents?.list ?? [];
    for (const entry of [manifest, ...manifest.projectAgents]) {
      const matches = roster.filter(agent => agent.id === entry.agentId);
      if (matches.length !== 1 || matches[0].workspace !== entry.agent.workspace ||
          typeof entry.agent.workspace !== "string" ||
          entry.agent.agentDir !== undefined && matches[0].agentDir !== entry.agent.agentDir) {
        throw new Error("Source rollback without an identity capture requires its intact Native roster");
      }
    }
    if (assignedCapture) await assertSourceResumeCurrent(ctx, manifest, custody);
  }
  return custody;
}

function assignedCaptureForSourceResume(manifest: MigrationActivationManifest, custody: MigrationSourceIdentityCustody): TargetWorkspaceIdentities | undefined {
  const capture = manifest.targetWorkspaceIdentities;
  if (!capture) return undefined;
  if (capture.migrationId !== undefined || capture.assignmentEpoch === undefined) throw new Error("Source rollback cannot consume a migration-bound target identity capture");
  assertTargetIdentityCustody(capture, { uid: custody.uid, gatewayId: custody.gatewayId, podUid: custody.podUid, assignmentEpoch: custody.epoch });
  return capture;
}

async function assertSourceResumeCurrent(ctx: BrokerCtx, manifest: Awaited<ReturnType<typeof readActivationManifest>>, custody: MigrationSourceIdentityCustody): Promise<void> {
  assertSourceIdentityCustody(custody, await sourceMigrationIdentityCustody(ctx, manifest.slug, custody.migrationId));
  if (!isDeepStrictEqual(manifest, await readActivationManifest(OPENCLAW_DIR, manifest.slug))) {
    throw new Error("Source rollback activation manifest changed");
  }
}

async function restoreSourceIdentityAfterRoster(ctx: BrokerCtx, manifest: Awaited<ReturnType<typeof readActivationManifest>>, safeManifest: Awaited<ReturnType<typeof readActivationManifest>>, custody: MigrationSourceIdentityCustody | undefined): Promise<void> {
  if (!custody) return;
  const assertCurrent = () => assertSourceResumeCurrent(ctx, manifest, custody);
  if (safeManifest.sourceWorkspaceIdentities) {
    await assertCurrent();
    await restoreSourceWorkspaceIdentities(safeManifest, resolveOpenClawStateDir(), custody, assertCurrent);
  } else {
    const capture = assignedCaptureForSourceResume(manifest, custody);
    if (capture) await restoreTargetWorkspaceIdentities(capture, manifest.slug, activationManifestAgentIds(manifest), resolveOpenClawStateDir(), { custody: capture, assertCurrent, privateWorkspaces: privateProjectWorkspaceAgentIds(manifest) });
  }
}

function sharedImportWithoutIdentityWitness(ctx: BrokerCtx, opts: { resumeExistingSharedCustody?: boolean; migrationId?: string; beforeRuntimePublish?: () => Promise<void> }): boolean {
  return !ctx.isIsolatedGateway() && !opts.resumeExistingSharedCustody && !!opts.migrationId && !opts.beforeRuntimePublish;
}

function importedRosterNeedsAcknowledgement(manifest: MigrationActivationManifest, sourceIdentity: MigrationSourceIdentityCustody | undefined): boolean {
  return !sourceIdentity || manifest.sourceWorkspaceIdentities !== undefined || manifest.targetWorkspaceIdentities !== undefined;
}

const MAX_NATIVE_RETAINED_ROSTER_AGENTS = 32;

async function restoreMissingSharedSourceRoster(
  ctx: BrokerCtx, entries: readonly Record<string, unknown>[],
  retainedSharedRoster: readonly FleetBrokerAgentAnchor[],
  opts: { slug: string; migrationId: string; signal?: AbortSignal; assertSourceCurrent: () => Promise<void> },
): Promise<boolean> {
  const stateDir = resolveOpenClawStateDir();
  if (entries.some(entry => entry.agentDir !== undefined &&
    (typeof entry.id !== "string" || entry.agentDir !== path.join(stateDir, "agents", entry.id, "agent")))) return false;
  const configured = new Set(userAgentIdsInRoster(await freshRosterConfig(ctx), opts.slug));
  const missing = entries.filter(entry => typeof entry.id !== "string" || !configured.has(entry.id));
  if (missing.length === 0) return true;
  const missingIds = new Set(missing.map(entry => entry.id));
  await restoreRetainedUserRoster(ctx, missing, {
    ...opts, retainedSharedRoster: retainedSharedRoster.filter(({ agentId }) => missingIds.has(agentId)),
  });
  return true;
}

async function ensureImportedUserRoster(
  ctx: BrokerCtx,
  manifest: MigrationActivationManifest,
  sourceIdentity: MigrationSourceIdentityCustody | undefined,
  opts: { signal?: AbortSignal; migrationId?: string; assertSourceCurrent?: () => Promise<void> },
  retainedSharedRoster?: readonly FleetBrokerAgentAnchor[],
): Promise<void> {
  if (!importedRosterNeedsAcknowledgement(manifest, sourceIdentity)) return;
  const { slug } = manifest;
  const entries = [manifest.agent, ...manifest.projectAgents.map(entry => entry.agent)];
  const isolated = ctx.isIsolatedGateway();
  const batchShared = retainedSharedRoster !== undefined && entries.length <= MAX_NATIVE_RETAINED_ROSTER_AGENTS;
  if (sourceIdentity && batchShared && opts.migrationId && opts.assertSourceCurrent) {
    const restored = await restoreMissingSharedSourceRoster(ctx, entries, retainedSharedRoster, {
      slug, migrationId: opts.migrationId, signal: opts.signal, assertSourceCurrent: opts.assertSourceCurrent,
    });
    if (restored) return;
  }
  if (!sourceIdentity && opts.migrationId && (batchShared || isolated && postgresAgentStoreConfigured())) {
    await restoreRetainedUserRoster(ctx, entries, { slug, migrationId: opts.migrationId, signal: opts.signal, retainedSharedRoster });
    return;
  }
  const rosterStartedAt = Date.now();
  await ensureUserRosterAgents(ctx, entries, `[import:${slug}]`, {
    signal: opts.signal,
    waitForAppliedRevision: false,
  });
  ctx.log(`[import:${slug}] native roster admission in ${Date.now() - rosterStartedAt}ms`);
}

function asRecord(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

function dormantChannelPatch(id: string, channel: unknown): Record<string, unknown> {
  const entry = asRecord(channel);
  const accounts = asRecord(entry?.accounts);
  if (id === "mattermost" && !entry?.botToken) {
    return {
      enabled: true,
      ...(accounts
        ? { accounts: Object.fromEntries(Object.keys(accounts).map(accountId => [accountId, { enabled: false }])) }
        : {}),
    };
  }
  return { enabled: false };
}

async function keepIsolatedRuntimeDormant(ctx: BrokerCtx): Promise<void> {
  await applyConfigPatch({ buildPatch: current => ({
    cron: { enabled: false },
    channels: Object.fromEntries(Object.entries(asRecord(asRecord(current)?.channels) ?? {})
      .map(([id, channel]) => [id, dormantChannelPatch(id, channel)])),
  }) }, { rpc: ctx.rpc, cache: ctx.configCache, log: ctx.log });
}

async function prepareImportControlRuntime(ctx: BrokerCtx, slug: string, signal?: AbortSignal) {
  const configuredBuilder = isConfiguredGatewayUser(slug);
  if (!configuredBuilder) return { configuredBuilder, ownerMmUserId: undefined };
  const ownerMmUserId = validOwnerMmUserId(slug, (await snapshotForSlug(ctx, slug))?.customerMmUserId);
  ctx.log(`[import:${slug}] waiting for the user control runtime before roster activation`);
  const controlRuntimeWaitStartedAt = Date.now();
  await waitForAppliedConfigRevision(ctx.rpc, slug, {
    timeoutMs: USER_IMPORT_STARTUP_TIMEOUT_MS,
    signal,
    acceptSupersedingRevision: true,
  });
  ctx.log(`[import:${slug}] User control runtime is ready for roster activation in ${Date.now() - controlRuntimeWaitStartedAt}ms`);
  return { configuredBuilder, ownerMmUserId };
}

async function prepareImportedProjectAgents(ctx: BrokerCtx, manifest: MigrationActivationManifest, signal?: AbortSignal) {
  const { slug } = manifest;
  const githubProjectAgents = manifest.projectAgents.flatMap(entry => {
    const agent = parseAgentId(entry.agentId);
    return agent.kind === "project" && entry.agent.workspace === projectAgentWorkspace(path.join(CUSTOMERS_DIR, slug), agent.project) ? [agent.project] : [];
  });
  await restoreGithubProjectAgentWorkspaces(slug, githubProjectAgents, signal);
  const control = await prepareImportControlRuntime(ctx, slug, signal);
  const projectSnapshot = control.configuredBuilder && githubProjectAgents.length > 0 ? await snapshotForSlug(ctx, slug) : null;
  return { ...control, projectSnapshot };
}

type ImportedUserActivationOptions = {
  signal?: AbortSignal;
  resumeExistingSharedCustody?: boolean;
  migrationId?: string;
  beforeRuntimePublish?: () => Promise<void>;
  deferRuntimeVerification?: true;
  sharedToSharedRoster?: true;
};

function prepareImportedSharedAnchors(
  ctx: BrokerCtx,
  manifest: MigrationActivationManifest,
  opts: ImportedUserActivationOptions,
  sourceIdentity?: MigrationSourceIdentityCustody,
) {
  const useWorkspaceWitness = opts.sharedToSharedRoster && !opts.resumeExistingSharedCustody &&
    opts.beforeRuntimePublish && opts.migrationId;
  return prepareUserSharedAnchors(ctx, {
    slug: manifest.slug,
    agentIds: activationManifestAgentIds(manifest),
    allowQuiescingExisting: opts.resumeExistingSharedCustody,
    migrationId: opts.migrationId,
    ...(sourceIdentity && manifest.sourceWorkspaceIdentities ? { sourceResume: sourceIdentity } : {}),
    ...(useWorkspaceWitness ? { sharedTargetWorkspace: manifest.targetWorkspaceIdentities ?? null } : {}),
  });
}

function manifestForImportActivation(
  safeManifest: MigrationActivationManifest,
  dormant: boolean,
): MigrationActivationManifest {
  if (!dormant) return safeManifest;
  return {
    ...safeManifest,
    mattermostAccount: { ...safeManifest.mattermostAccount, enabled: false },
    projectAgents: safeManifest.projectAgents.map((agent) => ({
      ...agent,
      mattermostAccount: { ...agent.mattermostAccount, enabled: false },
    })),
  };
}

function isolatedActivationPatchOptions(input: {
  configuredBuilder: boolean;
  slug: string;
  ownerMmUserId: string | undefined;
  projectSnapshot: FleetBrokerUserSnapshot | null;
}) {
  if (!input.configuredBuilder) return {};
  const { slug, ownerMmUserId, projectSnapshot } = input;
  return {
    authInheritanceAnchor: {
      agentId: SAFE_DEFAULT_AGENT_ID,
      agent: buildSafeDefaultAgent(),
    },
    ownerCommandsPatch: (current: unknown) => userOwnerCommandsPatch(current, slug, ownerMmUserId),
    projectCheckoutCwd: (agent: Record<string, unknown>, current: unknown) => {
      const parsed = parseAgentId(String(agent.id));
      if (parsed.kind !== "project" || !projectSnapshot || !githubCheckoutReady(projectSnapshot, parsed.project)) return undefined;
      const sandbox = (agent.sandbox as ProjectRosterEntry["sandbox"])?.mode ?? projectRosterConfig(current)?.defaults?.sandbox?.mode ?? "off";
      return sandbox === "off" ? path.join(CUSTOMERS_DIR, slug, "projects", parsed.project) : undefined;
    },
  };
}

async function settleDeferredImportVerification(
  ctx: BrokerCtx,
  input: {
    slug: string;
    safeManifest: MigrationActivationManifest;
    accountIds: readonly string[];
    patch: { configNoop?: boolean; secretContractChanged?: boolean };
    secretMaterial: SecretMaterialLedger;
    signal?: AbortSignal;
  },
): Promise<void> {
  const { slug, safeManifest, accountIds, patch, secretMaterial, signal } = input;
  const revisionWaitStartedAt = Date.now();
  await waitForAppliedConfigRevision(ctx.rpc, slug, { signal });
  ctx.log(`[import:${slug}] final config revision confirmed in ${Date.now() - revisionWaitStartedAt}ms`);
  const hotReloadSecretCheck: HotReloadSecretCheck = {
    slug,
    agentIds: activationManifestAgentIds(safeManifest),
    accountIds,
    configReloadedSecrets: patch.configNoop !== true && patch.secretContractChanged === true,
  };
  const resolved = !secretMaterial.changed || (
    !secretMaterial.authStoreChanged &&
    await secretsResolvedByConfigHotReload(ctx, `[import:${slug}]`, hotReloadSecretCheck, signal)
  );
  if (resolved && ctx.pendingRuntimeSecrets.get(slug) === secretMaterial) {
    ctx.pendingRuntimeSecrets.delete(slug);
  }
}

async function activateImportedUser(
  ctx: BrokerCtx,
  slug: string,
  opts: ImportedUserActivationOptions | undefined,
): Promise<{ appliedFingerprint: string; verificationPending?: string }> {
  opts ??= {};
  if (sharedImportWithoutIdentityWitness(ctx, opts)) {
    throw new Error("Shared migration activation requires an original workspace identity witness");
  }
  const manifest = await readActivationManifest(OPENCLAW_DIR, slug);
  const sourceIdentity = await sourceIdentityForResume(ctx, manifest, opts);
  const { configuredBuilder, ownerMmUserId, projectSnapshot } = await prepareImportedProjectAgents(ctx, manifest, opts.signal);
  const secretMaterial = ctx.pendingRuntimeSecrets.get(slug) ?? createSecretMaterialLedger();
  ctx.pendingRuntimeSecrets.set(slug, secretMaterial);
  const { manifest: safeManifest, secretsChanged } = await materializeActivationManifestSecret(
    OPENCLAW_DIR,
    manifest,
  );
  secretMaterial.noteIf(secretsChanged, "Mattermost account secrets file changed");
  const routingActivationReason = `[import:${slug}] account-level Mattermost binding changed`;
  setRepoSshCommand(path.join(CUSTOMERS_DIR, slug), slug);
  ctx.log(`[import:${slug}] canonical workspace Git metadata ready`);
  const sharedAnchors = await prepareImportedSharedAnchors(ctx, safeManifest, opts, sourceIdentity);
  await deleteSupersededUserAgents(ctx, {
    slug,
    evictionSlugs: [],
    keepAgentIds: activationManifestAgentIds(safeManifest),
    logPrefix: `[import:${slug}]`,
    purpose: "import",
  });
  await ensureImportedUserRoster(ctx, safeManifest, sourceIdentity, {
    ...opts, ...(sourceIdentity ? { assertSourceCurrent: () => assertSourceResumeCurrent(ctx, manifest, sourceIdentity) } : {}),
  }, sharedAnchors?.retainedSharedRoster);
  const dormantIsolated = configuredBuilder && opts.deferRuntimeVerification === true;
  if (dormantIsolated) await keepIsolatedRuntimeDormant(ctx);
  await restoreSourceIdentityAfterRoster(ctx, manifest, safeManifest, sourceIdentity);
  await sharedAnchors?.report();
  await materializeUserBrokerProfiles(
    activationManifestAgentIds(safeManifest),
    slug,
    ctx.log,
    secretMaterial,
    `[import:${slug}]`,
  );
  if (ctx.isIsolatedGateway()) {
    const restore = await restoreModelCredentialOauthStoreForSlug(slug, {
      logFn: (message) => ctx.log(`[import:${slug}] ${message}`),
    });
    secretMaterial.noteAuthStoreIf(restore.restored, "model credential OAuth store restored");
  }
  const accountIds = [
    safeManifest.accountId,
    ...safeManifest.projectAgents.map((agent) => agent.accountId),
  ];
  const routingActivationBaseline = await captureMattermostRoutingActivationBaseline(
    ctx.rpc,
    accountIds,
  );
  if (sourceIdentity) await assertSourceResumeCurrent(ctx, manifest, sourceIdentity);
  await prepareUserRuntimePublication(opts);
  const patch = await applyOpenClawActivationManifest(manifestForImportActivation(safeManifest, dormantIsolated), {
    rpc: ctx.rpc,
    cache: ctx.configCache,
    signal: opts.signal,
    log: ctx.log,
    gatewayClass: ctx.isIsolatedGateway() ? "isolated" : "shared",
    platformMemorySearch: (agentId) => platformOpenAiEmbeddingsEnabled() ? platformOpenAiEmbeddingMemorySearch(agentId) : undefined,
    ...isolatedActivationPatchOptions({ configuredBuilder, slug, ownerMmUserId, projectSnapshot }),
    onRoutingActivationRequired: (accountIds) => {
      markMattermostRoutingActivationPending(
        OPENCLAW_DIR,
        routingActivationReason,
        accountIds,
        routingActivationBaseline,
      );
    },
  });
  ctx.log(`[import:${slug}] activation config patch in ${patch.elapsedMs}ms`);
  secretMaterial.noteIf(patch.configNoop !== true && patch.secretContractChanged !== false, "activation config patch changed the config");
  if (opts.deferRuntimeVerification) {
    await settleDeferredImportVerification(ctx, {
      slug,
      safeManifest,
      accountIds,
      patch,
      secretMaterial,
      signal: opts.signal,
    });
    return { appliedFingerprint: manifest.appliedFingerprint };
  }
  const verificationPending = await settleActivatedImport(ctx, {
    slug,
    patch,
    secretMaterial,
    signal: opts.signal,
    agentIds: activationManifestAgentIds(safeManifest),
    accountIds,
    configuredUserRouting: configuredBuilder
      ? { accountIds, baseline: routingActivationBaseline }
      : undefined,
  });
  return { appliedFingerprint: manifest.appliedFingerprint, verificationPending };
}

// The patch above is the commit: from here the user is this gateway's, and
// every step is verification of a runtime that is reloading around it. Reporting
// a step it could not confirm keeps the import — rolling it back would unmount
// work that succeeded and send the retry into the same reload.
async function settleActivatedImport(
  ctx: BrokerCtx,
  input: {
    slug: string;
    patch: {
      routingActivationRequired: boolean;
      restartExistingAccountIds?: string[];
      configNoop?: boolean;
      secretContractChanged?: boolean;
    };
    secretMaterial: SecretMaterialLedger;
    signal?: AbortSignal;
    agentIds: readonly string[];
    accountIds: readonly string[];
    configuredUserRouting?: {
      accountIds: readonly string[];
      baseline: Readonly<Record<string, number>>;
    };
  },
): Promise<string | undefined> {
  const { slug, patch, secretMaterial, signal, agentIds, accountIds, configuredUserRouting } = input;
  try {
    const revisionWaitStartedAt = Date.now();
    await waitForAppliedConfigRevision(ctx.rpc, slug, { signal });
    ctx.log(`[import:${slug}] final config revision confirmed in ${Date.now() - revisionWaitStartedAt}ms`);
    await reloadRuntimeSecretsIfChanged(ctx, `[import:${slug}]`, secretMaterial, signal, {
      slug,
      agentIds,
      accountIds,
      configReloadedSecrets: patch.configNoop !== true && patch.secretContractChanged === true,
    });
    if (ctx.pendingRuntimeSecrets.get(slug) === secretMaterial) ctx.pendingRuntimeSecrets.delete(slug);
    if (configuredUserRouting && patch.configNoop === true) {
      await activateMattermostRoutingAfterConfigPatch(
        ctx.rpc,
        OPENCLAW_DIR,
        ctx.log,
        {
          accountIds: configuredUserRouting.accountIds,
          baseline: configuredUserRouting.baseline,
          configNoop: true,
          required: patch.routingActivationRequired,
          reason: `[import:${slug}] account-level Mattermost binding changed`,
          currentSlug: slug,
          evictionSlugs: [],
        },
      );
    } else if (
      patch.routingActivationRequired || mattermostRoutingActivationPending(OPENCLAW_DIR)
    ) {
      await activatePendingMattermostRouting(
        ctx.rpc,
        OPENCLAW_DIR,
        ctx.log,
        {
          restartAccountIds: patch.restartExistingAccountIds ?? [],
          restartConfiguredPending: true,
        },
      );
    }
    await removeActivationManifest(OPENCLAW_DIR, slug);
    await logActivatedDefaultAgentModel(ctx, slug);
    ctx.log(`[import:${slug}] activation complete`);
    return undefined;
  } catch (error) {
    if (signal?.aborted) throw error;
    return reportPendingVerification(
      ctx,
      slug,
      error instanceof Error ? error.message : String(error),
    );
  }
}

function reportPendingVerification(ctx: BrokerCtx, slug: string, reason: string): string {
  ctx.log(
    `[import:${slug}] ⚠ activation committed; verification incomplete — the reconcile ` +
    `converges the rest: ${reason}`,
  );
  return reason;
}

export function projectCheckoutScopeForRuntime(
  slug: string,
  env: NodeJS.ProcessEnv = process.env,
): FleetBrokerProjectCheckoutScope {
  const gatewayClass = env.GATEWAY_CLASS?.trim();
  const includesProjects = gatewayClass === "shared" || (
    isIsolatedGatewayClassValue(gatewayClass) &&
    userClaimSlug(env) === slug
  );
  return includesProjects
    ? "workspace-and-projects"
    : WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE;
}

async function stopRetainedConfiguredUserAccounts(ctx: BrokerCtx, slug: string): Promise<SurgeOpenClawProcessGateState | null> {
  try {
    await stopStaleMattermostRoutingAccounts(ctx.rpc, {
      currentSlug: slug,
      desiredAccountIds: [],
      evictionSlugs: [],
    }, dlog);
    return null;
  } catch (error) {
    const status = await createSurgeOpenClawProcessSupervisorClient(OPENCLAW_DIR).status().catch((statusError) => {
      ctx.log(`[remove:${slug}] cannot verify held OpenClaw: ${String(statusError)}`);
      return null;
    });
    if (!process.env.POD_UID || status?.podUid !== process.env.POD_UID ||
      status.mode !== "held" || !["held", "cancelling"].includes(status.phase)) throw error;
    ctx.log(`[remove:${slug}] OpenClaw supervisor confirms this pod has no running chat accounts`);
    return status;
  }
}

async function uninitializedHeldUser(agentIds: readonly string[], held: SurgeOpenClawProcessGateState | null): Promise<boolean> {
  if (!held) return false;
  const config = readOpenClawConfig() as { database?: Parameters<typeof uninitializedUserState>[2] };
  if (!uninitializedUserState(resolveOpenClawStateDir(), agentIds, config.database ?? {}, held.podUid)) return false;
  const current = await createSurgeOpenClawProcessSupervisorClient(OPENCLAW_DIR).status();
  return JSON.stringify(current) === JSON.stringify(held);
}

interface HeldDetachReceipt {
  ok?: boolean;
  agentId?: string;
  detached?: boolean;
  storePreserved?: boolean;
  purgeFailed?: boolean;
  failed?: unknown[];
  error?: { type?: string; message?: string };
}

function hasPreservedAgentDetach(payload: HeldDetachReceipt | null, agentId: string): boolean {
  return payload?.ok === true && payload.agentId === agentId &&
    payload.detached === true && payload.storePreserved === true &&
    payload.purgeFailed !== true && (payload.failed?.length ?? 0) === 0;
}

function heldDetachAlreadyAbsent(result: OpenClawCommandResult, agentId: string): boolean {
  let payload: HeldDetachReceipt | null;
  try { payload = JSON.parse(result.stdout); }
  catch { throw new Error(`Native offline detach returned invalid JSON for ${agentId}`); }
  if (result.code === 1 && payload?.ok === false && payload.error?.type === "cli_error" &&
      payload.error.message === `agent "${agentId}" not found`) return true;
  if (result.code !== 0 || !hasPreservedAgentDetach(payload, agentId)) {
    const reason = typeof payload?.error?.message === "string" ? `: ${payload.error.message}` : "";
    throw new Error(`Native offline detach did not confirm preserved stores for ${agentId} (exit ${result.code})${reason}`);
  }
  return false;
}

async function detachHeldImportedAgents(
  ctx: BrokerCtx,
  slug: string,
  agentIds: readonly string[],
  target: NonNullable<Parameters<NonNullable<UserLifecycleAdapter["removeImportedUserBySlug"]>>[3]>,
): Promise<void> {
  const supervisor = createSurgeOpenClawProcessSupervisorClient(OPENCLAW_DIR);
  const assertHeld = async () => {
    await target.assertCurrent();
    const current = await supervisor.status();
    if (!process.env.POD_UID || current.podUid !== process.env.POD_UID ||
        current.role !== "target" || current.mode !== "held" ||
        !["held", "cancelling"].includes(current.phase) ||
        current.migrationId !== target.migrationId || current.slug !== slug ||
        current.targetPodUid !== target.targetPodUid || current.podUid !== target.targetPodUid) {
      throw new Error("import cleanup no longer owns its stopped isolated target");
    }
  };
  try {
    for (const agentId of agentIds) {
      await assertHeld();
      const result = await runOpenClaw(["agents", "detach", agentId, "--force", "--json"], {
        env: { ...process.env, OPENCLAW_STATE_DIR: resolveOpenClawStateDir(), OPENCLAW_CONFIG_PATH: OPENCLAW_CONFIG },
      });
      await assertHeld();
      if (heldDetachAlreadyAbsent(result, agentId)) {
        ctx.log(`[remove:${slug}] Native reports ${agentId} already absent after deletion admission`);
        continue;
      }
      ctx.log(`[remove:${slug}] Native detached ${agentId} offline and confirmed preserved stores`);
    }
    await assertHeld();
  } finally {
    for (const agentId of agentIds) ctx.confirmedActiveRosterAgents.delete(agentId);
    invalidateConfigCache(ctx);
  }
}

async function agentIdsToReleaseForRemoval(
  ctx: BrokerCtx,
  candidateAgentIds: readonly string[],
  erasureAgentIds: readonly string[] | undefined,
): Promise<readonly string[]> {
  if (erasureAgentIds !== undefined || candidateAgentIds.length === 0) return candidateAgentIds;
  const rostered = new Set(agentIdsFromConfig(await freshRosterConfig(ctx)));
  return candidateAgentIds.filter((agentId) => rostered.has(agentId));
}

async function removeImportedUserBySlug(
  ctx: BrokerCtx,
  slug: string,
  options: {
    evictionBatch?: readonly string[];
    currentEvictionBatch?: () => Promise<readonly string[]>;
    targetCleanup?: Parameters<NonNullable<UserLifecycleAdapter["removeImportedUserBySlug"]>>[3];
    erasureAgentIds?: readonly string[];
  },
): Promise<RemoveUserResult> {
  const { evictionBatch, currentEvictionBatch, targetCleanup, erasureAgentIds } = options;
  assertSharedErasureAgentCoverage(slug, erasureAgentIds);
  const wasMounted =
    fs.existsSync(path.join(CUSTOMERS_DIR, slug)) ||
    listLocalDefaultAgentWiredSlugs(CUSTOMERS_DIR, (s) => s === slug).includes(slug);
  if (!wasMounted && !isConfiguredGatewayUser(slug) && !erasureAgentIds) return { wasMounted: false, steps: [] };
  if (isConfiguredGatewayUser(slug)) {
    const held = await stopRetainedConfiguredUserAccounts(ctx, slug);
    const agentIds = agentIdsForMigration(slug).filter(agentId => !isSafeDefaultAgentPortableStatePath(`agents/${agentId}`));
    if (await uninitializedHeldUser(agentIds, held)) ctx.log(`[remove:${slug}] no user Native state exists on this held pod; retained user configuration`);
    else if (held && targetCleanup) await detachHeldImportedAgents(ctx, slug, agentIds, targetCleanup);
    else await releaseAgentsAndInvalidateCache(ctx, agentIds, `[remove:${slug}]`);
    clearMountedMarker(CUSTOMERS_DIR, slug);
    clearMigratingInPin(CUSTOMERS_DIR, slug);
    ctx.configRemovedForEviction.delete(slug);
    await removeActivationManifest(OPENCLAW_DIR, slug);
    dlog(`[remove:${slug}] retained configured user overlay during imported cleanup`);
    return { wasMounted: true, steps: [], retained: true };
  }
  const remaining = await applyRemoveUserConfigPatch(
    ctx,
    slug,
    userDefaultAgentId(slug),
    evictionBatch,
    currentEvictionBatch,
  );
  if (!remaining.includes(slug)) {
    ctx.configRemovedForEviction.delete(slug);
    return { wasMounted: true, steps: ["config-patch-remove"], retained: true };
  }
  if (currentEvictionBatch && !(await currentEvictionBatch()).includes(slug)) {
    ctx.configRemovedForEviction.delete(slug);
    return { wasMounted: true, steps: ["config-patch-remove"], retained: true };
  }
  const candidateAgentIds = [...new Set([...agentIdsForMigration(slug), ...(erasureAgentIds ?? [])])];
  const toRelease = await agentIdsToReleaseForRemoval(ctx, candidateAgentIds, erasureAgentIds);
  const agentDirs = await releaseAgentState(
    candidateAgentIds,
    {
      releaseAgents: () => releaseAgentsAndInvalidateCache(ctx, toRelease, `[remove:${slug}]`),
      procRoot: ctx.procRoot,
    },
    { ignoreReadOnlyConnections: true },
  );
  await removeDepartedUserFileState(slug, { log: ctx.log });
  if (!isConfiguredGatewayUser(slug)) await giveUpDepartedUserGitKey(ctx, slug, erasureAgentIds !== undefined);
  await removeAgentDirs(agentDirs);
  await removeActivationManifest(OPENCLAW_DIR, slug);
  await assertSharedErasureRosterRemoved(ctx, slug, erasureAgentIds);
  return { wasMounted, steps: ["config-patch-remove", "delete-dir"],
    ...(erasureAgentIds ? { releasedAgentIds: [...erasureAgentIds] } : {}) };
}

function assertSharedErasureAgentCoverage(slug: string, agentIds: readonly string[] | undefined): void {
  if (agentIds && (isConfiguredGatewayUser(slug) || agentIds.some(id => !agentIdBelongsToSlug(id, slug)))) {
    throw new Error("Invalid Shared user erasure agent coverage");
  }
}

async function assertSharedErasureRosterRemoved(ctx: BrokerCtx, slug: string, agentIds: readonly string[] | undefined): Promise<void> {
  if (agentIds && userAgentIdsInRoster(await freshRosterConfig(ctx), slug).length > 0) {
    throw new Error("Shared user erasure retained configured Native agents");
  }
}

function buildResumedIsolatedChannelsPatch(
  slug: string,
  desired: Record<string, unknown>,
  currentChannels: Record<string, unknown> | undefined,
  rebuild: boolean,
): Record<string, unknown> {
  const currentMattermostAccounts = Object.keys(asRecord(asRecord(currentChannels?.mattermost)?.accounts) ?? {})
    .filter(id => id === `${slug}-coach` || id.startsWith(`${slug}-proj-`));
  if (rebuild) {
    return {
      mattermost: {
        enabled: true,
        accounts: Object.fromEntries(currentMattermostAccounts.map(id => [id, { enabled: true }])),
      },
    };
  }
  const desiredChannels = asRecord(desired.channels) ?? {};
  const desiredMattermost = asRecord(desiredChannels.mattermost);
  const desiredMattermostAccounts = asRecord(desiredMattermost?.accounts) ?? {};
  const resumedMattermostAccounts = Object.fromEntries([
    ...currentMattermostAccounts.map(accountId => [
      accountId,
      { enabled: asRecord(desiredMattermostAccounts[accountId])?.enabled ?? true },
    ]),
    ...Object.entries(desiredMattermostAccounts).map(([accountId, account]) => [
      accountId,
      { enabled: asRecord(account)?.enabled ?? true },
    ]),
  ]);
  const channels = Object.fromEntries(Object.entries(desiredChannels).map(([id, channel]) => {
    const entry = asRecord(channel);
    if (id === "mattermost") {
      return [id, {
        enabled: entry?.enabled ?? true,
        ...(Object.keys(resumedMattermostAccounts).length > 0 ? { accounts: resumedMattermostAccounts } : {}),
      }];
    }
    const accounts = asRecord(entry?.accounts);
    return [id, {
      enabled: entry?.enabled ?? true,
      ...(accounts ? {
        accounts: Object.fromEntries(Object.entries(accounts).map(([accountId, account]) =>
          [accountId, { enabled: asRecord(account)?.enabled ?? true }])),
      } : {}),
    }];
  }));
  if (!desiredMattermost && currentMattermostAccounts.length > 0) {
    channels.mattermost = { enabled: true, accounts: resumedMattermostAccounts };
  }
  return channels;
}

function resumedChannelsForOwner(
  current: unknown, snapshot: FleetBrokerUserSnapshot, desired: Record<string, unknown>, rebuild: boolean,
) {
  const channels = buildResumedIsolatedChannelsPatch(snapshot.slug, desired, asRecord(asRecord(current)?.channels), rebuild);
  const accounts = asRecord(asRecord(channels.mattermost)?.accounts);
  const coach = asRecord(accounts?.[`${snapshot.slug}-coach`]);
  if (coach?.enabled === true) Object.assign(coach, coachMentionPatch(current, snapshot, { accepted: desired }));
  return channels;
}

function resumedOwnerMattermostAccountEnabled(config: unknown, slug: string): boolean {
  const channels = asRecord(asRecord(config)?.channels);
  const accounts = asRecord(asRecord(channels?.mattermost)?.accounts);
  return asRecord(accounts?.[`${slug}-coach`])?.enabled === true;
}

function reassertAssignedRuntimeWorkspaceContext(snapshot: FleetBrokerUserSnapshot): void {
  reassertConvergedContextFilesForSlug({
    username: snapshot.slug,
    planInputs: snapshot.planInputs,
    timeZone: snapshot.timeZone ?? null,
    contextFilePolicy: snapshot.contextFilePolicy,
  });
}

function hasServingRuntimeSnapshot(
  snapshot: FleetBrokerUserSnapshot | null,
  uid: string,
  slug: string,
): snapshot is FleetBrokerUserSnapshot {
  return snapshot?.uid === uid && snapshot.slug === slug && snapshot.gatewayId === process.env.GATEWAY_ID &&
    snapshot.runtimeMutationFenced === false && !snapshot.restoreAuthority;
}

async function resumeAssignedIsolatedRuntime(ctx: BrokerCtx, slug: string): Promise<void> {
  if (!ctx.isIsolatedGateway() || !isConfiguredGatewayUser(slug)) throw new Error("Target runtime activation requires its configured user");
  const uid = await ctx.client.uidForSlug(slug);
  const [snapshot, assignments] = await Promise.all([uid ? ctx.client.userSnapshot(uid) : null, ctx.client.assignmentRoster()]);
  if (!uid || !hasServingRuntimeSnapshot(snapshot, uid, slug) ||
      !assignments.some(assignment => assignment.uid === uid && assignment.state === "serving")) {
    throw new Error("Target runtime activation requires its current serving assignment");
  }
  const desired = readAcceptedUserConfig(OPENCLAW_DIR);
  const rebuild = hasDurableConfigProjection(OPENCLAW_DIR, slug);
  const current = await freshRosterConfig(ctx);
  if (rebuild && !resumedOwnerMattermostAccountEnabled(current, slug)) {
    await ctx.client.reconcileProjectAgentMembership(uid);
    reassertAssignedRuntimeWorkspaceContext(snapshot);
    await freshRosterConfig(ctx);
  }
  const secrets = ctx.pendingRuntimeSecrets.get(slug);
  if (secrets) {
    await reloadRuntimeSecretsIfChanged(ctx, `[resume:${slug}]`, secrets);
    ctx.pendingRuntimeSecrets.delete(slug);
  }
  const talk = rebuild ? undefined : asRecord(desired.talk);
  await applyConfigPatch({ buildPatch: (latest) => ({
    cron: { enabled: asRecord(desired.cron)?.enabled ?? true },
    ...(talk ? { talk: { agentId: talk.agentId ?? null } } : {}),
    channels: resumedChannelsForOwner(latest, snapshot, desired, rebuild),
  }) }, { rpc: convergedConfigRpc(ctx), cache: ctx.configCache, log: ctx.log });
  await setUserChannelsRunning(ctx.rpc, slug, true);
  await enableSystemConfigWatch(OPENCLAW_DIR, slug);
  await removeActivationManifest(OPENCLAW_DIR, slug);
}

async function resumeAssignedSharedRuntime(ctx: BrokerCtx, slug: string, migrationId: string | undefined): Promise<void> {
  if (!migrationId) throw new Error("Shared target runtime activation requires its migration");
  const uid = await ctx.client.uidForSlug(slug);
  const [snapshot, assignments] = await Promise.all([uid ? ctx.client.userSnapshot(uid) : null, ctx.client.assignmentRoster()]);
  if (!uid || !hasServingRuntimeSnapshot(snapshot, uid, slug) ||
      !assignments.some(assignment => assignment.uid === uid && assignment.state === "serving")) {
    throw new Error("Shared target runtime activation requires its current serving assignment");
  }
  if (hasSharedDurableConfigRestore(OPENCLAW_DIR, migrationId, slug) &&
      !resumedOwnerMattermostAccountEnabled(await freshRosterConfig(ctx), slug)) {
    await ctx.client.reconcileProjectAgentMembership(uid);
    reassertAssignedRuntimeWorkspaceContext(snapshot);
    invalidateConfigCache(ctx);
  }
  await applyConfigPatch({ buildPatch: (current) => {
    const accounts = asRecord(asRecord(asRecord(current)?.channels)?.mattermost)?.accounts;
    const ownerAccounts = Object.keys(asRecord(accounts) ?? {}).filter(id => id === `${slug}-coach` || id.startsWith(`${slug}-proj-`));
    if (!ownerAccounts.includes(`${slug}-coach`)) throw new Error("Shared target has no mounted Mattermost account");
    return { channels: { mattermost: { accounts: Object.fromEntries(ownerAccounts.map(id => [id, { enabled: true }])) } } };
  } }, { rpc: convergedConfigRpc(ctx), cache: ctx.configCache, log: ctx.log });
  await setUserChannelsRunning(ctx.rpc, slug, true);
}

function runtimeUpdateOperations(ctx: BrokerCtx): Pick<UserLifecycleAdapter,
  "applyAddUserConfigPatch" | "reconcileConfiguredUserProjectAgents" | "applyRemoveUserConfigPatch" | "resumeUser" |
  "prepareImportDir" | "activateImportedUser" | "removeImportedUserBySlug" | "releaseAgent" | "detachSourceAgents"> {
  return {
    applyAddUserConfigPatch: (snapshot, mmUpdate, callOpts) =>
      openClawRuntimeUpdateGuard.run(async () => {
        callOpts?.runtimePublication?.invalidateFingerprint();
        try {
          return await applyAddUserConfigPatch(ctx, snapshot, mmUpdate, callOpts);
        } catch (error) {
          clearConfirmedRosterAgentsForSlug(ctx, snapshot.slug);
          throw error;
        }
      }, {
        signal: callOpts?.signal,
        slug: snapshot.slug,
        evicting: callOpts?.evictionBatch,
        holdUntil: callOpts?.runtimePublication?.settled,
        label: `add:${snapshot.slug}`,
      }),
    reconcileConfiguredUserProjectAgents: (snapshot, options) =>
      openClawRuntimeUpdateGuard.run(async () => {
        options?.runtimePublication?.invalidateFingerprint();
        return reconcileConfiguredUserProjectAgents(ctx, snapshot, options);
      }, {
        signal: options?.signal,
        slug: snapshot.slug,
        holdUntil: options?.runtimePublication?.settled,
        label: `project-agents:${snapshot.slug}`,
      }),
    applyRemoveUserConfigPatch: (slug, agentId, evictionBatch, currentEvictionBatch) =>
      openClawRuntimeUpdateGuard.run(() =>
        applyRemoveUserConfigPatch(ctx, slug, agentId, evictionBatch, currentEvictionBatch), { slug, evicting: evictionBatch, label: `remove:${slug}` }),
    resumeUser: (slug, resumeOptions) => openClawRuntimeUpdateGuard.run(async () => {
      if (resumeOptions?.role === "target") {
        return ctx.isIsolatedGateway() ? resumeAssignedIsolatedRuntime(ctx, slug) : resumeAssignedSharedRuntime(ctx, slug, resumeOptions.migrationId);
      }
      clearConfirmedRosterAgentsForSlug(ctx, slug);
      const manifest = await readActivationManifest(OPENCLAW_DIR, slug).catch((error: NodeJS.ErrnoException) => {
        if (error.code === "ENOENT") return null;
        throw error;
      });
      if (manifest) await activateImportedUser(ctx, slug, { resumeExistingSharedCustody: true, migrationId: resumeOptions?.migrationId });
      await setUserChannelsRunning(ctx.rpc, slug, true);
    }, { ignorePublications: true, label: `resume:${slug}`, priority: "migration" }),
    prepareImportDir: (slug, mode) => openClawRuntimeUpdateGuard.run(() =>
      prepareImportDir(ctx, slug, mode, agentStateRelease(ctx, `[prepare-import:${slug}]`)), { slug, label: `prepare-import:${slug}`, priority: "migration" }),
    activateImportedUser: (slug, callOpts) =>
      openClawRuntimeUpdateGuard.run(() => activateImportedUser(ctx, slug, callOpts), {
        signal: callOpts?.signal,
        slug,
        label: `activate-import:${slug}`,
        priority: "migration",
      }),
    removeImportedUserBySlug: (slug, evictionBatch, currentEvictionBatch, targetCleanup, erasureAgentIds) =>
      openClawRuntimeUpdateGuard.run(() =>
        removeImportedUserBySlug(ctx, slug, { evictionBatch, currentEvictionBatch, targetCleanup, erasureAgentIds }),
      { slug, evicting: evictionBatch, label: `remove-import:${slug}`, priority: "migration" }),
    releaseAgent: async (slug, agentId, signal) => {
      if (!agentIdBelongsToSlug(agentId, slug)) throw new Error(`agent ${agentId} does not belong to ${slug}`);
      await openClawRuntimeUpdateGuard.run(() => releaseAgentsAndInvalidateCache(ctx, [agentId], `[release:${agentId}]`),
        { slug, ...(signal ? { signal } : {}), label: `release:${agentId}`, priority: "migration" });
    },
    detachSourceAgents: (slug, agentIds, signal) => openClawRuntimeUpdateGuard.run(
      () => ctx.isIsolatedGateway() ? detachBuilderSourceAgents(ctx, slug, agentIds, signal)
        : detachAgentsInBatches(ctx, slug, agentIds, () => signal.throwIfAborted()),
      { signal, slug, label: `detach:${slug}`, priority: "migration" },
    ),
  };
}

export function buildBrokeredLifecycleAdapter(
  opts: BuildBrokeredLifecycleAdapterOptions,
): UserLifecycleAdapter {
  const ctx: BrokerCtx = {
    client: opts.client,
    rpc: opts.rpc,
    log: opts.log,
    isIsolatedGateway: opts.isIsolatedGateway ?? (() => false),
    configCache: { current: undefined, hash: "" },
    snapshotsByUid: new Map(),
    snapshotsBySlug: new Map(),
    projectCheckoutScope: opts.projectCheckoutScope,
    configRemovedForEviction: new Set(),
    confirmedActiveRosterAgents: new Set(),
    pendingRuntimeSecrets: new Map(),
    procRoot: opts.procRoot ?? PROC_ROOT,
  };
  const adapter: UserLifecycleAdapter = {
    log: opts.log,
    isIsolatedGateway: ctx.isIsolatedGateway,
    isConfiguredUser: (slug) =>
      Boolean(opts.isIsolatedGateway?.()) && isConfiguredGatewayUser(slug),
    configuredUserOverlayPresent: (slug) =>
      Boolean(opts.isIsolatedGateway?.()) &&
      isConfiguredGatewayUser(slug) &&
      userClaimOverlaySlug() === slug,
    materializeBrokerProfiles: async (slug) => {
      const agentId = `octogee-${slug}-coach`;
      await fsp.mkdir(path.join(AGENTS_DIR, agentId, "agent"), { recursive: true });
      const secretMaterial = ctx.pendingRuntimeSecrets.get(slug) ?? createSecretMaterialLedger();
      ctx.pendingRuntimeSecrets.set(slug, secretMaterial);
      await materializeUserBrokerProfiles([agentId], slug, opts.log, secretMaterial);
    },
    projectCheckoutScope: (slug) =>
      ctx.snapshotsBySlug.get(slug)?.projectCheckoutScope
      ?? ctx.projectCheckoutScope?.(slug)
      ?? WORKSPACE_ONLY_PROJECT_CHECKOUT_SCOPE,
    userDefaultAgentWiredInOpenclawConfig: (slug) =>
      userDefaultAgentWiredInOpenclawConfig(OPENCLAW_CONFIG, slug),
    hasUserAgentRuntime: (slug) =>
      userAgentRuntimePresent(AGENTS_DIR, slug),
    listLocalUserSlugs: () =>
      opts.isIsolatedGateway?.()
        ? listLocalUserDirs(CUSTOMERS_DIR).filter((slug) =>
          isConfiguredGatewayUser(slug) && hasMountedMarker(CUSTOMERS_DIR, slug))
        : listLocalDefaultAgentWiredSlugs(CUSTOMERS_DIR, (slug) =>
          userDefaultAgentWiredInOpenclawConfig(OPENCLAW_CONFIG, slug),
        ),
    listLocalUserDirs: () => listLocalUserDirs(CUSTOMERS_DIR),
    userMountMarked: (slug) => hasMountedMarker(CUSTOMERS_DIR, slug),
    writeMountMarker: (slug) => writeMountedMarker(CUSTOMERS_DIR, slug),
    clearMountMarker: (slug) => clearMountedMarker(CUSTOMERS_DIR, slug),
    userMigratingIn: (slug) => isMigratingInPinned(CUSTOMERS_DIR, slug, MIGRATING_IN_PIN_TTL_MS),
    markUserMigratingIn: (slug) => writeMigratingInPin(CUSTOMERS_DIR, slug),
    clearUserMigratingIn: (slug) => clearMigratingInPin(CUSTOMERS_DIR, slug),
    listMigratingInSlugs: () => listMigratingInSlugs(CUSTOMERS_DIR, MIGRATING_IN_PIN_TTL_MS),

    mattermostAccountsMatchMount: (uid, slug) => mattermostAccountsMatchMount(ctx, uid, slug),
    loadUserSnapshot: async (uid, options) => {
      if (options?.refresh) invalidateSnapshot(ctx, uid);
      const snapshot = await snapshotForUid(ctx, uid);
      return snapshot ? toUserSnapshot(snapshot) : null;
    },
    seedUserSnapshotForMigration: (snapshot) => {
      cacheSnapshot(ctx, snapshot);
    },
    provisionDefaultAgentAutomation: async (snapshot) => {
      await provisionDefaultAgentAutomation(ctx.rpc, snapshot);
    },
    setProvisioningStatus: async (uid, status) => {
      await opts.client.setProvisioningStatus(uid, status);
      invalidateSnapshot(ctx, uid);
    },
    setRepoUrl: async (uid, repoUrl) => {
      await opts.client.setRepoUrl(uid, repoUrl);
      invalidateSnapshot(ctx, uid);
    },
    setMattermostFields: async (uid, mmUpdate) => {
      await opts.client.setMattermostFields(uid, mmUpdate);
      invalidateSnapshot(ctx, uid);
    },
    ensureAgentIds: async (uid, agentIds) => {
      await opts.client.ensureAgentIds(uid, agentIds);
      invalidateSnapshot(ctx, uid);
    },

    hasUserDir: (slug) => fs.existsSync(path.join(CUSTOMERS_DIR, slug)),
    hasWorkspaceGitDir: (slug) => fs.existsSync(path.join(CUSTOMERS_DIR, slug, ".git")),
    hasGitRemote: (slug) => userRepositoryHasCanonicalRemote(path.join(CUSTOMERS_DIR, slug)),
    ensureUserDirectories,
    writeUserTemplateFiles,
    removePartialWorkspace,
    deleteDepartedUserState: (slug) => removeDepartedUserFileState(slug, { log: opts.log }),
    cloneWorkspaceRepo,
    initWorkspaceRepoFromExistingDir: (userCtx, provisioningPath) => provisioningPath === "service"
      ? initWorkspaceRepo(userCtx.customerDir, userCtx.slug, { ensureWorkspaceRepo: null, prepareRepository: setRepoSshCommand })
      : initWorkspaceRepo(userCtx.customerDir, userCtx.slug),
    provisioningService: brokeredServiceProvisioning(opts.client),
    hasUserSshKey: () => true,
    generateUserSshKey,
    ensureGitHttpAuth: async (slug) => {
      if (typeof brokeredGitHost.ensureHttpToken === "function") {
        await brokeredGitHost.ensureHttpToken(slug, { forceRefresh: true });
      } else if (typeof brokeredGitHost.issueHttpToken === "function") {
        const issued = await brokeredGitHost.issueHttpToken(slug);
        brokeredGitHost.seedHttpToken?.(slug, issued);
      }
    },
    gitHost: brokeredGitHost,
    readLocalUserPubKey,
    giveUpUserGitKey: (slug) => giveUpGitKey(ctx, slug),
    blobSyncForSlug: async (slug) => {
      await blobSyncForSlug(slug, { store: createBrokeredBlobStore(opts.client) });
    },
    restoreByosubForAgent: async (slug) =>
      ctx.isIsolatedGateway()
        ? restoreModelCredentialOauthStoreForSlug(slug)
        : { restored: false, present: false },
    reassertByotForUser: (userData) => {
      const snapshot = typeof userData.username === "string" ? ctx.snapshotsBySlug.get(userData.username) : undefined;
      return syncModelCredentialsForUser(
        snapshot?.resolvedPolicy ? { ...userData, resolvedPolicy: snapshot.resolvedPolicy } : userData,
        {
          applyConfigPatch: (args, options) =>
            applyConfigPatch(args, { ...options, rpc: ctx.rpc, cache: ctx.configCache }),
          triggerSecretsReload: () => reloadRuntimeSecrets(ctx, "[byot-sync]"),
        },
      );
    },
    reassertConvergedContextFilesForUser: async (userData) => {
      const snapshot = typeof userData.username === "string" ? ctx.snapshotsBySlug.get(userData.username) : undefined;
      reassertConvergedContextFilesForSlug(
        snapshot?.contextFilePolicy ? { ...userData, contextFilePolicy: snapshot.contextFilePolicy } : userData,
      );
    },
    listProjectsNeedingClone: (slug) => listProjectsNeedingClone(ctx, slug),
    cloneProjectRepo: (slug, project, repo, options) => cloneProjectRepoForTarget(ctx, slug, project, repo, options),
    provisionMattermostUser: (userCtx) => opts.client.provisionMattermost(userCtx.uid),
    ...runtimeUpdateOperations(ctx),
    cancelPendingEviction: (slug) => ctx.configRemovedForEviction.delete(slug),
    waitForAccountHealthy: (p) => waitForAccountHealthy(ctx, p),
    projectAgentsHealthy: (snapshot) => projectAgentsRuntimeReady({ ...snapshot, rpc: ctx.rpc }),
    reportProvisioned: (userCtx, report) => opts.client.reportProvisioned(userCtx.uid, report),
    uidForSlug: (slug) => opts.client.uidForSlug(slug),
    quiesceUser: (slug, timeoutMs, opts) => quiesceUser(ctx, slug, timeoutMs, opts),
    schedulerMigration: (slug, request) => migrateUserScheduler(ctx.rpc, slug, agentIdsForMigration(slug), request),
    schedulerReady: async () => { await ctx.rpc.configGet(); },
    sourceMigrationIdentityCustody: (slug, migrationId) => sourceMigrationIdentityCustody(ctx, slug, migrationId),
    sourceMigrationAgentAnchors: async (slug, migrationId) => {
      const custody = await sourceMigrationIdentityCustody(ctx, slug, migrationId);
      const current = await ctx.client.readAgentAnchors({ slug, uid: custody.uid, migrationId });
      assertSourceIdentityCustody(custody, await sourceMigrationIdentityCustody(ctx, slug, migrationId));
      return current.anchors.filter(anchor => anchor.agentId !== SAFE_DEFAULT_AGENT_ID);
    },
    sourceAssignedAgentAnchors: async (slug, migrationId) => {
      const custody = await sourceMigrationIdentityCustody(ctx, slug, migrationId);
      const current = await ctx.client.readAgentAnchors({ slug, uid: custody.uid });
      assertSourceIdentityCustody(custody, await sourceMigrationIdentityCustody(ctx, slug, migrationId));
      return current.anchors.filter(anchor => anchor.agentId !== SAFE_DEFAULT_AGENT_ID);
    },
    listExportPaths,
    prepareKeyImportDir: (slug) => prepareKeyImportDir(ctx, slug),
    targetMigrationIdentityCustody: (slug, migrationId) => targetMigrationIdentityCustody(ctx, slug, migrationId),
    exportOpenClawActivationManifest: (slug, options) =>
      exportSourceActivationManifest(ctx, slug, options),
  };
  return adapter;
}

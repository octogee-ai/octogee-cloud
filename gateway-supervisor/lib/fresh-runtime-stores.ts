import { createHash } from "node:crypto";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { isDeepStrictEqual } from "node:util";
import type { AgentStoreUnmountCoverage } from "@octogee/shared/types/fleet-controller";
import type { FleetBrokerGatewayStateAnchor, FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { OPENCLAW_CONFIG } from "@octogee/core/config";
import { SAFE_DEFAULT_AGENT_ID } from "./openclaw-config-users.js";
import { queryAgentStore, writeAgentStore } from "@octogee/core/agent-postgres";
import { transferAgentTranscripts } from "@octogee/core/agent-transcripts";
import { publishTranscriptArchives } from "./transcript-checkpoint.js";
import {
  agentStorePath, isAgentAnchor, readLocalAgentAnchors, readLocalGatewayStateAnchor, verifyAgentAnchorInPostgres,
  verifyGatewayStateAnchorInPostgres,
} from "./agent-anchor-record.js";
import { assertUserStorePath } from "./postgres-anchor-file.js";
import { readLocalAuxiliaryAnchors, verifyAuxiliaryAnchorInPostgres } from "./user-auxiliary-anchors.js";
import type { FleetBrokerClient } from "./fleet-broker-client.js";
import { localStateStorePath } from "./openclaw-state-store.js";

function absent(file: string): Promise<boolean> {
  return fs.lstat(file).then(() => false, error => {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return true;
    throw error;
  });
}

async function checkStoreFiles(stateDir: string, file: string): Promise<boolean> {
  await assertUserStorePath(stateDir, file);
  for (const sidecar of [file + "-wal", file + "-shm"]) {
    if (!await absent(sidecar)) throw new Error("Fresh runtime store contains an unexpected local database sidecar");
  }
  return absent(file);
}

export async function assertNoLocalAgentStores(stateDir: string, agentIds: readonly string[]): Promise<void> {
  const missing = await Promise.all(agentIds.map(agentId => checkStoreFiles(stateDir, agentStorePath(stateDir, agentId))));
  if (missing.some(value => !value)) throw new Error("Fresh restore would attach an existing local agent store");
}

async function assertTargetOwnsSchema(anchor: FleetBrokerGatewayStateAnchor): Promise<void> {
  const [row] = await queryAgentStore(anchor,
    "SELECT current_user = pg_get_userbyid(nspowner) AS own FROM pg_namespace WHERE nspname = $1", [anchor.schema]);
  if (row?.own !== true) throw new Error("Fresh runtime store does not use the target's database role");
}

function fingerprintsFor(anchor: FleetBrokerGatewayStateAnchor): string[] {
  return ["id:" + anchor.storeId, "schema:" + anchor.schema].map(identity =>
    createHash("sha256").update(identity).digest("hex"));
}

function sourceIdentityMatches(anchor: FleetBrokerGatewayStateAnchor, fingerprints: ReadonlySet<string>): boolean {
  return fingerprintsFor(anchor).some(hash => fingerprints.has(hash));
}

function freshRestoreMarkerPath(stateDir: string, migrationId: string): string {
  return path.join(stateDir, ".fresh-runtime-restore", createHash("sha256").update(migrationId).digest("hex"));
}

export async function hasExactFreshRestoreMarker(scope: {
  stateDir: string; migrationId: string; slug: string; uid: string; assignmentEpoch?: number;
}): Promise<boolean> {
  const marker = freshRestoreMarkerPath(scope.stateDir, scope.migrationId);
  await assertUserStorePath(scope.stateDir, marker);
  try {
    const stored = JSON.parse(await fs.readFile(marker, "utf8")) as {
      uid?: string; attemptId?: string; assignmentEpoch?: number; agents?: string[];
    } | null;
    return stored?.uid === scope.uid && typeof stored.attemptId === "string" && stored.attemptId.length > 0 &&
      Number.isSafeInteger(stored.assignmentEpoch) && (scope.assignmentEpoch === undefined || stored.assignmentEpoch === scope.assignmentEpoch) &&
      Array.isArray(stored.agents) && stored.agents.length > 0 &&
      stored.agents.every(agentId => typeof agentId === "string" && agentIdBelongsToSlug(agentId, scope.slug));
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return false;
    throw error;
  }
}

async function retainFreshRestoreMarker(marker: string, target: unknown, missing: readonly boolean[]): Promise<void> {
  if (await absent(marker)) {
    if (missing.some(value => !value)) throw new Error("Fresh restore would attach an existing local agent store");
    await fs.mkdir(path.dirname(marker), { recursive: true, mode: 0o700 });
    await fs.writeFile(marker, JSON.stringify(target), { flag: "wx", mode: 0o600 });
  } else if (!isDeepStrictEqual(target, JSON.parse(await fs.readFile(marker, "utf8")))) {
    throw new Error("Fresh runtime restore custody changed");
  }
}

function sortAgentAnchorsById<T extends { agentId: string }>(anchors: readonly T[]): T[] {
  return [...anchors].sort((left, right) => {
    if (left.agentId === right.agentId) return 0;
    return left.agentId < right.agentId ? -1 : 1;
  });
}

function assertBrokerStoreCustody(
  observed: Awaited<ReturnType<FleetBrokerClient["readAgentAnchors"]>>,
  local: Awaited<ReturnType<typeof readLocalAgentAnchors>>, missing: readonly boolean[],
): asserts observed is typeof observed & { sourceAnchorFingerprints: string[] } {
  if (!observed.freshRuntimeStoreState || !Array.isArray(observed.sourceAnchorFingerprints) ||
      (observed.freshRuntimeStoreState === "new" && local.length !== 0) ||
      (observed.freshRuntimeStoreState === "bound" && !isDeepStrictEqual(sortAgentAnchorsById(local), sortAgentAnchorsById(observed.anchors))) ||
      (observed.freshRuntimeStoreState !== "bound" && observed.anchors.length !== 0) ||
      missing.filter(value => !value).length !== local.length) {
    throw new Error("Fresh runtime store roster or custody changed");
  }
}

export async function prepareFreshRuntimeUserAgentAnchors(input: {
  stateDir: string;
  authority: FleetBrokerUserRestoreAuthority;
  agentIds: readonly string[];
  isolated: boolean;
  broker: Pick<FleetBrokerClient, "readAgentAnchors" | "reportAgentAnchors">;
}): Promise<{ report: () => Promise<void> }> {
  const { stateDir, authority, isolated, broker } = input;
  const { uid, slug, migrationId, attemptId, assignmentEpoch } = authority;
  if (authority.freshRuntimeStores !== true) throw new Error("Fresh runtime stores require explicit restore authority");
  const agentIds = [...new Set(input.agentIds)].sort();
  if (!agentIds.length || agentIds.length !== input.agentIds.length || agentIds.some(id => !agentIdBelongsToSlug(id, slug))) {
    throw new Error("Fresh runtime stores require the exact tenant roster");
  }
  const request = { uid, slug, configuredAgentIds: agentIds, freshRuntimeStoreRestore: { migrationId, assignmentEpoch, attemptId } };
  const marker = freshRestoreMarkerPath(stateDir, migrationId);
  await assertUserStorePath(stateDir, marker);
  const target = { attemptId, uid, assignmentEpoch, agents: agentIds };
  const missing = await Promise.all(agentIds.map(agentId => checkStoreFiles(stateDir, agentStorePath(stateDir, agentId))));
  const local = await readLocalAgentAnchors(stateDir, agentIds);
  await retainFreshRestoreMarker(marker, target, missing);
  const observed = await broker.readAgentAnchors(request);
  assertBrokerStoreCustody(observed, local, missing);
  const previous = new Set(observed.sourceAnchorFingerprints);
  const sources = observed.transcriptSources;
  if (!Array.isArray(sources) && observed.freshRuntimeStoreState !== "bound") {
    throw new Error("Fresh restore requires a transcript-aware fleet broker");
  }
  if (sources?.length && (!isDeepStrictEqual(sources.map(source => source.agentId).sort(), agentIds) ||
      sources.some(source => !isAgentAnchor(source) || !fingerprintsFor(source).every(hash => previous.has(hash))))) {
    throw new Error("Transcript source inventory differs from the reserved agent stores");
  }
  for (const anchor of local) {
    if (sourceIdentityMatches(anchor, previous)) throw new Error("Fresh restore would attach a source agent store");
    await verifyAgentAnchorInPostgres(anchor);
    await assertTargetOwnsSchema(anchor);
  }
  const currentGlobalStores = async () => {
    if (!isolated) return {};
    await assertUserStorePath(stateDir, localStateStorePath(stateDir));
    const state = readLocalGatewayStateAnchor(stateDir);
    if (!state || sourceIdentityMatches(state, previous)) {
      throw new Error("Fresh isolated restore has no distinct target gateway state store");
    }
    await verifyGatewayStateAnchorInPostgres(state);
    await assertTargetOwnsSchema(state);
    const auxiliary = await readLocalAuxiliaryAnchors(stateDir);
    for (const anchor of auxiliary) {
      if (sourceIdentityMatches(anchor, previous)) throw new Error("Fresh isolated restore found a source auxiliary store");
      await verifyAuxiliaryAnchorInPostgres(anchor);
      await assertTargetOwnsSchema(anchor);
    }
    return { state, auxiliary };
  };
  await currentGlobalStores();
  return {
    async report() {
      const anchors = await readLocalAgentAnchors(stateDir, agentIds);
      if (anchors.length !== agentIds.length) throw new Error("Fresh runtime stores did not initialize the complete roster");
      for (const anchor of anchors) {
        await checkStoreFiles(stateDir, agentStorePath(stateDir, anchor.agentId));
        if (sourceIdentityMatches(anchor, previous)) throw new Error("Fresh restore initialized a source agent store");
        await verifyAgentAnchorInPostgres(anchor);
        await assertTargetOwnsSchema(anchor);
      }
      // A failed history transfer must leave the old inventory authoritative.
      for (const source of sources ?? []) {
        const destination = anchors.find(anchor => anchor.agentId === source.agentId);
        if (!destination) throw new Error("Missing transcript destination");
        await writeAgentStore(destination, client => transferAgentTranscripts(client, source, destination));
        await publishTranscriptArchives(stateDir, destination);
      }
      await broker.reportAgentAnchors({ ...request, anchors, ...await currentGlobalStores() });
    },
  };
}

export function assertHeldRestoreConfigContents(contents: string, restoredSlug?: string): void {
  const config = JSON.parse(contents) as {
    cron?: { enabled?: boolean };
    channels?: Record<string, { enabled?: boolean; accounts?: Record<string, { enabled?: boolean }> }>;
  };
  const agents = agentIdsFromConfig(config);
  const heldRoster = restoredSlug === undefined ? isDeepStrictEqual(agents, [SAFE_DEFAULT_AGENT_ID])
    : agents.includes(SAFE_DEFAULT_AGENT_ID) && agents.every(agent => agent === SAFE_DEFAULT_AGENT_ID || agentIdBelongsToSlug(agent, restoredSlug));
  if (!heldRoster || config.cron?.enabled !== false ||
      Object.values(config.channels ?? {}).some(channel => channel.enabled !== false ||
        Object.values(channel.accounts ?? {}).some(account => account.enabled !== false))) {
    throw new Error("Fresh isolated restore requires a held gateway with its expected roster and all effects disabled");
  }
}

export async function assertHeldFreshConfig(restoredSlug?: string): Promise<void> {
  assertHeldRestoreConfigContents(await fs.readFile(OPENCLAW_CONFIG, "utf8"), restoredSlug);
}

function sharedReleasedTenantMarker(stateDir: string, podUid: string, slug: string): string {
  const key = createHash("sha256").update(JSON.stringify([podUid, slug])).digest("hex");
  return path.join(stateDir, ".released-shared-runtime", key);
}

export async function recordReleasedSharedRuntimeTenant(stateDir: string, podUid: string, slug: string): Promise<void> {
  const marker = sharedReleasedTenantMarker(stateDir, podUid, slug);
  await assertUserStorePath(stateDir, marker);
  await fs.mkdir(path.dirname(marker), { recursive: true, mode: 0o700 });
  try {
    await fs.writeFile(marker, "released\n", { flag: "wx", mode: 0o600 });
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
    await assertUserStorePath(stateDir, marker);
  }
}

export class SharedRuntimeAlreadyReleasedError extends Error {
  override name = "SharedRuntimeAlreadyReleasedError";
}

export async function assertSharedFreshRuntimeEligibility(stateDir: string, podUid: string, slug: string): Promise<void> {
  const marker = sharedReleasedTenantMarker(stateDir, podUid, slug);
  await assertUserStorePath(stateDir, marker);
  if (!await absent(marker)) throw new SharedRuntimeAlreadyReleasedError("Shared destination already released this tenant's local runtime");
  const root = path.join(stateDir, "agents");
  await assertUserStorePath(stateDir, root);
  const names = await fs.readdir(root).catch(error => {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return [];
    throw error;
  });
  await assertNoLocalAgentStores(stateDir, names.filter(id => agentIdBelongsToSlug(id, slug)));
}

type SharedUnmountIdentity = { migrationId: string; slug: string; podUid: string; agentIds: string[] };

function sharedUnmountReceiptDirectory(stateDir: string): string {
  return path.join(stateDir, ".shared-durable-unmounts");
}

export async function assertSharedDurableUnmountReceiptAvailable(stateDir: string): Promise<void> {
  const directory = sharedUnmountReceiptDirectory(stateDir);
  await assertUserStorePath(stateDir, directory);
  const parent = await absent(directory) ? stateDir : directory;
  if (!(await fs.stat(parent)).isDirectory()) throw new Error("Shared durable unmount receipt storage is not a directory");
  await fs.access(parent, fs.constants.W_OK | fs.constants.X_OK);
}

function sharedUnmountReceiptPath(stateDir: string, { migrationId, slug, podUid }: SharedUnmountIdentity): string {
  const key = createHash("sha256").update(JSON.stringify([migrationId, slug, podUid])).digest("hex");
  return path.join(sharedUnmountReceiptDirectory(stateDir), key);
}

export function sharedUnmountIdentity(migrationId: string, slug: string, coverage: AgentStoreUnmountCoverage): SharedUnmountIdentity {
  return { migrationId, slug, podUid: coverage.podUid, agentIds: [...coverage.agentIds].sort() };
}

export async function readCompletedSharedUnmount(stateDir: string, identity: SharedUnmountIdentity): Promise<boolean> {
  const marker = sharedUnmountReceiptPath(stateDir, identity);
  await assertUserStorePath(stateDir, marker);
  if (await absent(marker)) return false;
  if (!isDeepStrictEqual(identity, JSON.parse(await fs.readFile(marker, "utf8")))) {
    throw new Error("Shared durable unmount receipt has different tenant coverage");
  }
  await assertNoLocalAgentStores(stateDir, identity.agentIds);
  const configPath = process.env.OPENCLAW_CONFIG_PATH?.trim() || OPENCLAW_CONFIG;
  const config: unknown = JSON.parse(await fs.readFile(configPath, "utf8"));
  if (agentIdsFromConfig(config).some(agentId => agentIdBelongsToSlug(agentId, identity.slug))) {
    throw new Error("Shared durable unmount receipt no longer matches the live roster");
  }
  return true;
}

export async function recordCompletedSharedUnmount(stateDir: string, identity: SharedUnmountIdentity): Promise<void> {
  const marker = sharedUnmountReceiptPath(stateDir, identity);
  await assertUserStorePath(stateDir, marker);
  await retainFreshRestoreMarker(marker, identity, []);
}

import { createHash } from "node:crypto";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { isDeepStrictEqual } from "node:util";
import type { FleetBrokerGatewayStateAnchor, FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { OPENCLAW_CONFIG } from "@octogee/core/config";
import { SAFE_DEFAULT_AGENT_ID } from "./openclaw-config-users.js";
import { queryAgentStore } from "@octogee/core/agent-postgres";
import {
  agentStorePath, readLocalAgentAnchors, readLocalGatewayStateAnchor, verifyAgentAnchorInPostgres,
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

function sourceIdentityMatches(anchor: FleetBrokerGatewayStateAnchor, fingerprints: ReadonlySet<string>): boolean {
  return ["id:" + anchor.storeId, "schema:" + anchor.schema].some(identity =>
    fingerprints.has(createHash("sha256").update(identity).digest("hex")));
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

function assertBrokerStoreCustody(
  observed: Awaited<ReturnType<FleetBrokerClient["readAgentAnchors"]>>,
  local: Awaited<ReturnType<typeof readLocalAgentAnchors>>, missing: readonly boolean[],
): asserts observed is typeof observed & { sourceAnchorFingerprints: string[] } {
  if (!observed.freshRuntimeStoreState || !Array.isArray(observed.sourceAnchorFingerprints) ||
      (observed.freshRuntimeStoreState === "new" && local.length !== 0) ||
      (observed.freshRuntimeStoreState === "bound" && !isDeepStrictEqual(local, observed.anchors)) ||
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

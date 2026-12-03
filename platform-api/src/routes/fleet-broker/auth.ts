import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { gatewayKeyOwnerId } from "@octogee/core/gitea-naming";
import { heldNativeReturnBlocksOwnerDestination } from "@octogee/core/fleet-state";
import type { PlatformUserRecord, GatewayAssignment, GatewayRoot, PlatformStateRepositories, PlatformStateStore, Stored } from "@octogee/core/platform-state";
import { configuredUserPreparationAllowed } from "../../lib/user-preparation.js";
import type { Request, Response } from "express";
import { isValidUsername } from "@octogee/shared/types/identity";
import { projectGatewayDesiredRootForGateway } from "@octogee/shared/types/gateway-releases";
import { configuredUserCredentialBootstrapAllowed, projectGatewayMutableConfigForGateway, podBelongsToGateway } from "@octogee/core/gateway-live-release";
import { hasRunningUserMigration } from "../../lib/running-user-migration.js";
import { isDurableGatewayRoot, userCarriesAgentId } from "./shared.js";

export type GatewayBinding = Extract<Express.Request["boundTenant"], { kind: "gateway" }>;

export const FORBIDDEN = { error: "forbidden" } as const;

export function gitKeyHolder(bound: GatewayBinding): string | null {
  return bound.podName ? gatewayKeyOwnerId(bound.gatewayId, bound.podName) : null;
}

export function boundGateway(req: Request, res: Response): GatewayBinding | null {
  const bound = req.boundTenant;
  if (!bound || bound.kind !== "gateway") {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const claimed = typeof req.body?.gatewayId === "string" ? req.body.gatewayId : "";
  if (claimed && claimed !== bound.gatewayId) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return bound;
}

export async function findAssignedUserByAgentId(
  store: PlatformStateRepositories,
  gatewayId: string,
  agentId: string,
): Promise<Stored<PlatformUserRecord> | null> {
  const userRecords = await store.users.records.listByGateway(gatewayId);
  return userRecords.find((userRecord) => userCarriesAgentId(userRecord, agentId)) ?? null;
}

const AGENT_ID_CANDIDATE_LIMIT = 10;

export async function findAssignedOrInboundMigratingUserByAgentId(
  store: PlatformStateRepositories,
  gatewayId: string,
  agentId: string,
): Promise<Stored<PlatformUserRecord> | null> {
  const assigned = await findAssignedUserByAgentId(store, gatewayId, agentId);
  if (assigned) return assigned;

  for (const candidate of await store.users.records.listByAgentId(agentId, AGENT_ID_CANDIDATE_LIMIT)) {
    if (await hasRunningUserMigration(store, candidate.uid, gatewayId, "inbound")) return candidate;
  }
  return null;
}

export async function findAssignedOrInboundMigratingOrConfiguredUserByAgentId(
  store: PlatformStateRepositories,
  gatewayId: string,
  podName: string | undefined,
  agentId: string,
): Promise<Stored<PlatformUserRecord> | null> {
  if (readDurableRebuildCandidateHome(await store.fleetRegistry.get(gatewayId))?.phase === "preparing") return null;
  const admitted = await findAssignedOrInboundMigratingUserByAgentId(store, gatewayId, agentId);
  if (admitted) return admitted;

  const [gateway, candidates] = await Promise.all([
    store.gateways.roots.get(gatewayId),
    store.users.records.listByAgentId(agentId, AGENT_ID_CANDIDATE_LIMIT),
  ]);
  return candidates.find((candidate) =>
    candidate.slug !== null &&
    configuredUserCredentialBootstrapAllowed(gateway ?? undefined, {
      gatewayId,
      podName,
      slug: candidate.slug,
      uid: candidate.uid,
    })) ?? null;
}

async function readUnheldGatewayForCredentials(store: PlatformStateRepositories, gatewayId: string): Promise<Stored<GatewayRoot> | null> {
  const [gateway, runtime] = await Promise.all([store.gateways.roots.get(gatewayId), store.fleetRegistry.get(gatewayId)]);
  return readDurableRebuildCandidateHome(runtime)?.phase === "preparing" ? null : gateway;
}

export async function configuredUserSlugCredentialBootstrapAllowed(
  store: PlatformStateRepositories,
  gatewayId: string,
  podName: string | undefined,
  slug: string,
): Promise<boolean> {
  const gateway = await readUnheldGatewayForCredentials(store, gatewayId);
  const root = projectGatewayDesiredRootForGateway(gateway ?? undefined, gatewayId);
  if (!root) return false;
  const uid = root.ownerUid;
  if (typeof uid !== "string" || !configuredUserCredentialBootstrapAllowed(gateway ?? undefined, {
      gatewayId,
      podName,
      slug,
      uid,
    })) return false;
  const userRecord = await store.users.records.get(uid);
  if (userRecord?.slug !== slug) return false;
  const assignedGatewayId = userRecord.gateway?.gatewayId;
  if (assignedGatewayId === gatewayId) return true;
  if (await hasRunningUserMigration(store, uid, gatewayId, "inbound")) return true;
  return assignedGatewayId === undefined && userRecord.openclaw.status !== "complete" &&
    root.liveRelease === null && root.latestRelease === 1;
}


export async function requireAssignedUser(
  store: PlatformStateStore,
  req: Request,
  res: Response,
): Promise<{ bound: GatewayBinding; uid: string; userRecord: Stored<PlatformUserRecord> } | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const uid = typeof req.body?.uid === "string" ? req.body.uid : "";
  if (!uid) {
    res.status(400).json({ error: "uid_required" });
    return null;
  }
  const userRecord = await assignedUser(store, bound.gatewayId, uid);
  if (!userRecord) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return { bound, uid, userRecord };
}

export async function requireAssignedSlug(
  store: PlatformStateStore,
  req: Request,
  res: Response,
  preparingProjectRead = false,
  restoreReader?: (bound: GatewayBinding, slug: string) => Promise<string | null>,
): Promise<{ bound: GatewayBinding; uid: string; slug: string } | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const slug = typeof req.body?.slug === "string" ? req.body.slug : "";
  if (!isValidUsername(slug)) {
    res.status(400).json({ error: "invalid_slug" });
    return null;
  }
  const assignedUid = await findAssignedUidBySlug(store, bound.gatewayId, slug) ?? await restoreReader?.(bound, slug);
  const uid = assignedUid ?? (preparingProjectRead ? (await configuredUserNpmSubject(store, bound, slug, "preparation"))?.uid : null);
  if (!uid || (preparingProjectRead && await store.transaction({ readOnly: true, label: "fleet-broker.blob-target-import-hold" }, async tx => {
    const owner = await tx.users.records.get(uid);
    return owner ? heldNativeReturnBlocksOwnerDestination(tx, bound.gatewayId, owner) : true;
  }))) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return { bound, uid, slug };
}

export async function assignedUser(
  store: PlatformStateRepositories,
  gatewayId: string,
  uid: string,
): Promise<Stored<PlatformUserRecord> | null> {
  const userRecord = await store.users.records.get(uid);
  return userRecord?.gateway?.gatewayId === gatewayId ? userRecord : null;
}

// Defense-in-depth against pod identity spoofing: the KSA binds the BARE
// gateway; the pod self-reports its instance id, which under the simple-roll
// model must be the bare gateway id (legacy pods report nothing).
export function isRequestedRevisionAllowed(
  gatewayId: string,
  revisionId: string,
): boolean {
  if (!revisionId) return true; // legacy pod: no filtering
  return revisionId === gatewayId;
}

export async function resolveAssignedUsersRevisionGate(
  store: PlatformStateRepositories,
  gatewayId: string,
  podRevisionId: string,
  options: { requireDurableRoot?: boolean } = {},
): Promise<{ allowed: false } | { allowed: true }> {
  const gateway = await store.gateways.roots.get(gatewayId);
  if (
    (options.requireDurableRoot && (!gateway || !podRevisionId)) ||
    (gateway && !isDurableGatewayRoot(gateway, gatewayId))
  ) {
    return { allowed: false };
  }
  if (!isRequestedRevisionAllowed(gatewayId, podRevisionId)) return { allowed: false };
  return { allowed: true };
}

export function respondInvalidRevision(res: Response, gatewayId: string, revisionId: string): void {
  res.status(400).json({ error: "invalid_revision", gatewayId, revisionId });
}

function configuredUserNpmOwnerUid(input: {
  gatewayData: GatewayRoot | undefined;
  bound: GatewayBinding;
  slug: string;
}): string | null {
  const gateway = projectGatewayDesiredRootForGateway(
    input.gatewayData,
    input.bound.gatewayId,
  );
  const ownerUid = gateway?.ownerUid;
  if (typeof ownerUid !== "string") return null;
  if (!configuredUserCredentialBootstrapAllowed(input.gatewayData, {
    gatewayId: input.bound.gatewayId,
    podName: input.bound.podName,
    slug: input.slug,
    uid: ownerUid,
  })) return null;
  return ownerUid;
}

function assignedUserNpmUid(assignments: readonly GatewayAssignment[], slug: string): string | null {
  const matches = assignments.filter((assignment) => assignment.slug === slug);
  return matches.length === 1 ? matches[0]!.uid : null;
}

export async function configuredUserNpmSubject(
  store: PlatformStateRepositories,
  bound: GatewayBinding,
  slug: string,
  mode: "assignment-or-preparation" | "preparation" = "assignment-or-preparation",
): Promise<{ uid: string } | null> {
  if (!bound.podUid) return null;
  const [gateway, assignments] = await Promise.all([
    readUnheldGatewayForCredentials(store, bound.gatewayId),
    store.gateways.assignments.list(bound.gatewayId),
  ]);
  const ownerUid = configuredUserNpmOwnerUid({ gatewayData: gateway ?? undefined, bound, slug });
  if (!ownerUid) return null;
  const assignedUid = assignedUserNpmUid(assignments, slug);
  if (assignedUid === ownerUid && mode === "assignment-or-preparation") return { uid: ownerUid };
  if (assignments.length > 0 && assignedUid !== ownerUid) return null;
  return await configuredUserPreparationAllowed(store, bound, slug, ownerUid) ? { uid: ownerUid } : null;
}

export async function findAssignedUidBySlug(
  store: PlatformStateRepositories,
  gatewayId: string,
  slug: string,
): Promise<string | null> {
  const userRecords = await store.users.records.listByGateway(gatewayId);
  return userRecords.find((userRecord) => userRecord.slug === slug)?.uid ?? null;
}

export function configuredUserBootstrapRequest(
  gatewayId: string,
  podName: string | undefined,
  body: unknown,
): { slug: string } | null {
  const record = body && typeof body === "object" ? body as Record<string, unknown> : {};
  const requestedRevisionId = typeof record.revisionId === "string" ? record.revisionId : "";
  const slug = typeof record.slug === "string" ? record.slug : "";
  if (!isValidUsername(slug)) return null;
  if (!podBelongsToGateway(gatewayId, podName)) return null;
  if (requestedRevisionId && requestedRevisionId !== gatewayId) return null;
  return { slug };
}

export interface IsolatedRuntimeStateScope {
  gatewayId: string;
  podName: string | undefined;
  leaseId: string;
  generation: number;
  slug: string;
  uid: string;
  sourceMigration?: true;
}

export async function readIsolatedRuntimeStateScope(
  store: PlatformStateRepositories,
  input: { gatewayId: string; podName: string | undefined; slug: string },
): Promise<IsolatedRuntimeStateScope | null> {
  const gateway = (await readUnheldGatewayForCredentials(store, input.gatewayId)) ?? undefined;
  const config = projectGatewayMutableConfigForGateway(gateway, input.gatewayId);
  const uid = config?.ownerUid;
  const allocation = config?.allocation;
  if (
    typeof uid !== "string" ||
    !allocation ||
    !configuredUserCredentialBootstrapAllowed(gateway, { ...input, uid })
  ) return null;
  return { ...input, uid, leaseId: allocation.leaseId, generation: allocation.generation };
}

export async function requireConfiguredIsolatedRuntimeState(
  store: PlatformStateRepositories,
  req: Request,
  res: Response,
): Promise<IsolatedRuntimeStateScope | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const request = configuredUserBootstrapRequest(
    bound.gatewayId,
    bound.podName,
    req.body,
  );
  if (!request) {
    res.status(403).json(FORBIDDEN);
    return null;
  }

  const scope = await readIsolatedRuntimeStateScope(store, {
    gatewayId: bound.gatewayId,
    podName: bound.podName,
    slug: request.slug,
  });
  if (!scope) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  return scope;
}

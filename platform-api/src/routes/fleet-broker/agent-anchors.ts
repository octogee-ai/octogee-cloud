import type { WorkspaceProject } from "@octogee/core/platform-state";
import { assignedIsolatedAgentAnchorScopeIsCurrent, readAssignedIsolatedAgentAnchorScope, type AssignedIsolatedAgentAnchorScope } from "../../lib/assigned-isolated-agent-anchor-scope.js";
import { sharedAgentAnchorMigrationScope, sharedAssignedSourceSurgeAnchorScope } from "../../lib/shared-agent-anchor-migration.js";
import type { AgentStoreRecord, PlatformUserRecord, GatewayAssignment, GatewayRoot, PlatformStateRepositories, PlatformStateStore, Stored } from "@octogee/core/platform-state";
import { isolatedRuntimeMutationFenced } from "@octogee/core/gateway-retirement-claim";
import { Router, type Request, type Response } from "express";
import { logger } from "@octogee/core/http/logging";
import { parseAgentId, projectAgentId } from "@octogee/shared/types/identity";
import { projectAgentConfigured } from "@octogee/shared/types/project";
import type { FleetBrokerAgentAnchor, FleetBrokerAuxiliaryAnchor, FleetBrokerAgentAnchorMigration, FleetBrokerAgentAnchors, FleetBrokerGatewayStateAnchor } from "@octogee/shared/types/fleet-broker";
import { projectGatewayDesiredRootForGateway } from "@octogee/shared/types/gateway-releases";
import { configuredUserCredentialBootstrapAllowed, projectGatewayMutableConfigForGateway } from "@octogee/core/gateway-live-release";
import { FORBIDDEN, type GatewayBinding, type IsolatedRuntimeStateScope, boundGateway, configuredUserBootstrapRequest, requireConfiguredIsolatedRuntimeState } from "./auth.js";
import type { ResolvedFleetBrokerRouteDeps } from "./deps.js";
import { runBrokered } from "./shared.js";
import { freshRuntimeStoreRequest, handleFreshRuntimeStoreRequest } from "./fresh-runtime-stores.js";

function hasFreshRuntimeStoreFence(user: PlatformUserRecord | null): boolean {
  return (user?.fences.restoreFence as { freshRuntimeStores?: unknown } | undefined)?.freshRuntimeStores === true;
}

interface SharedAgentAnchorScope {
  sharedToShared?: true;
  builderToShared?: true;
  migration?: FleetBrokerAgentAnchorMigration;
  sourceSurge?: FleetBrokerAgentAnchorMigration;
  gatewayId: string;
  podName: string | undefined;
  podUid?: string;
  uid: string;
  slug: string;
  assignmentEpoch: number;
  assignmentState: "serving" | "quiescing";
}

type ConfiguredAgentAnchorScope = IsolatedRuntimeStateScope | AssignedIsolatedAgentAnchorScope;
type AgentAnchorScope = ConfiguredAgentAnchorScope | SharedAgentAnchorScope;

async function requireNonMigratingIsolatedAgentAnchorScope(
  store: PlatformStateStore, req: Request, res: Response,
  { bound, gateway, slug }: { bound: GatewayBinding; gateway: Stored<GatewayRoot> | null; slug: string }, now: number,
): Promise<ConfiguredAgentAnchorScope | null> {
  if (gateway?.allocation != null) return requireConfiguredIsolatedRuntimeState(store, req, res);
  const scope = await readAssignedIsolatedAgentAnchorScope(store, {
    gatewayId: bound.gatewayId, podName: bound.podName, podUid: bound.podUid, boundOwnerUid: bound.ownerUid, slug,
    requestedUid: req.body.uid, requestedEpoch: req.body.assignmentEpoch,
  }, now);
  if (!scope) res.status(403).json(FORBIDDEN);
  return scope;
}

async function requireAssignedIsolatedMigrationAnchors(
  store: PlatformStateStore, req: Request, res: Response, { bound, slug }: { bound: GatewayBinding; slug: string }, now: number,
): Promise<AssignedIsolatedAgentAnchorScope | null> {
  const migrationId: unknown = req.body.migrationId;
  if (typeof migrationId !== "string" || req.body.migration !== undefined) {
    res.status(403).json(FORBIDDEN);
    return null;
  }
  const scope = await store.transaction({ label: "fleet-broker.assigned-isolated-anchor-source", readOnly: true }, tx =>
    readAssignedIsolatedAgentAnchorScope(tx, {
      gatewayId: bound.gatewayId, podName: bound.podName, podUid: bound.podUid, boundOwnerUid: bound.ownerUid, slug,
      requestedUid: req.body.uid, requestedEpoch: req.body.assignmentEpoch, sourceMigrationId: migrationId,
    }, now));
  if (!scope) res.status(403).json(FORBIDDEN);
  return scope;
}

function agentAnchorAssignment(
  scope: Pick<SharedAgentAnchorScope, "gatewayId" | "uid" | "slug">,
  assignment: GatewayAssignment | null,
): Pick<SharedAgentAnchorScope, "assignmentEpoch" | "assignmentState"> | null {
  if (!assignment || assignment.gatewayId !== scope.gatewayId || assignment.slug !== scope.slug ||
      (assignment.state !== "serving" && assignment.state !== "quiescing")) return null;
  return { assignmentEpoch: assignment.epoch, assignmentState: assignment.state };
}

function sharedAgentAnchorScopeCurrent(
  scope: Pick<SharedAgentAnchorScope, "gatewayId" | "uid" | "slug">,
  gatewayData: unknown,
  userRecord: PlatformUserRecord | null,
  assignmentRecord: GatewayAssignment | null,
): SharedAgentAnchorScope | null {
  const gateway = projectGatewayDesiredRootForGateway(gatewayData, scope.gatewayId);
  const assignment = agentAnchorAssignment(scope, assignmentRecord);
  if (!gateway || gateway.gatewayClass !== "shared" || gateway.retirementClaim != null ||
      (gateway.desiredStatus !== "running" && gateway.desiredStatus !== "draining") ||
      userRecord?.gateway?.gatewayId !== scope.gatewayId || userRecord.slug !== scope.slug ||
      !assignment) return null;
  return { ...scope, podName: undefined, ...assignment };
}

async function requireAgentAnchorScope(store: PlatformStateStore, req: Request, res: Response, now: number): Promise<AgentAnchorScope | null> {
  const bound = boundGateway(req, res);
  if (!bound) return null;
  const request = configuredUserBootstrapRequest(bound.gatewayId, bound.podName, req.body);
  if (!request) { res.status(403).json(FORBIDDEN); return null; }
  const gateway = await store.gateways.roots.get(bound.gatewayId);
  const uid = req.body?.uid ?? bound.ownerUid ?? gateway?.ownerUid;
  if (validAnchorUid(uid)) {
    const user = await store.users.records.get(uid);
    if (hasFreshRuntimeStoreFence(user)) {
      res.status(403).json(FORBIDDEN);
      return null;
    }
  }
  if (projectGatewayDesiredRootForGateway(gateway, bound.gatewayId)?.gatewayClass !== "shared") {
    return requireIsolatedAgentAnchorScope(store, req, res, { bound, gateway, slug: request.slug }, now);
  }
  if (migrationAnchorRequest(req)) {
    return requireMigratingAgentAnchorScope(store, req, res, bound, request.slug);
  }
  return requireAssignedSharedAgentAnchorScope(store, req, res, bound, { slug: request.slug, gateway });
}

async function requireIsolatedAgentAnchorScope(
  store: PlatformStateStore, req: Request, res: Response,
  scope: { bound: GatewayBinding; gateway: Stored<GatewayRoot> | null; slug: string }, now: number,
): Promise<AgentAnchorScope | null> {
  const { bound, gateway, slug } = scope;
  if (!migrationAnchorRequest(req)) return requireNonMigratingIsolatedAgentAnchorScope(store, req, res, scope, now);
  if (!req.path.endsWith("/read")) { res.status(403).json(FORBIDDEN); return null; }
  if (await migrationSourceGatewayId(store, req) === bound.gatewayId) {
    if (gateway?.allocation != null) {
      const allocated = await requireConfiguredIsolatedRuntimeState(store, req, res);
      return allocated ? { ...allocated, sourceMigration: true } : null;
    }
    return requireAssignedIsolatedMigrationAnchors(store, req, res, { bound, slug: slug }, now);
  }
  return requireMigratingAgentAnchorScope(store, req, res, bound, slug);
}

async function requireAssignedSharedAgentAnchorScope(
  store: PlatformStateStore, req: Request, res: Response, bound: GatewayBinding, { slug, gateway }: { slug: string; gateway: Stored<GatewayRoot> | null },
): Promise<SharedAgentAnchorScope | null> {
  const uid: unknown = req.body?.uid;
  if (!validAnchorUid(uid)) { res.status(403).json(FORBIDDEN); return null; }
  const [userRecord, assignment] = await Promise.all([
    store.users.records.get(uid),
    store.gateways.assignments.get(bound.gatewayId, uid),
  ]);
  let scope = sharedAgentAnchorScopeCurrent({ gatewayId: bound.gatewayId, uid, slug }, gateway, userRecord, assignment);
  if (!scope) { res.status(403).json(FORBIDDEN); return null; }
  const operationId = userRecord?.fences.migration?.operationId;
  if (scope.assignmentState === "quiescing" && operationId) {
    const migrationScope = await sharedMigratingAnchorScope(store, bound, { uid, slug, operationId });
    if (!migrationScope || migrationScope.uid !== uid) { res.status(403).json(FORBIDDEN); return null; }
    scope = { ...migrationScope, podName: bound.podName };
  }
  if (req.path.endsWith("/report") &&
      (req.body.assignmentEpoch !== scope.assignmentEpoch || req.body.assignmentState !== scope.assignmentState)) {
    res.status(403).json(FORBIDDEN); return null;
  }
  return { ...scope, podName: bound.podName, podUid: bound.podUid };
}

function validAnchorUid(uid: unknown): uid is string {
  return typeof uid === "string" && uid.length > 0 && uid.length <= 128 && !uid.includes("/");
}

function sharedMigratingAnchorScope(
  store: PlatformStateStore, bound: GatewayBinding, { uid, slug, operationId }: { uid: string; slug: string; operationId: string },
) {
  return store.transaction({ label: "fleet-broker.shared-anchor-scope", readOnly: true }, async (tx) => operationId.startsWith("surge-")
    ? sharedAssignedSourceSurgeAnchorScope(tx, { gatewayId: bound.gatewayId, podUid: bound.podUid, uid, slug, migrationId: operationId })
    : sharedAgentAnchorMigrationScope(tx, { gatewayId: bound.gatewayId, slug, migrationId: `mig-${operationId}` }));
}

function migrationAnchorRequest(req: Request): boolean {
  return req.body?.migrationId !== undefined || req.body?.migration !== undefined;
}

async function migrationSourceGatewayId(store: PlatformStateRepositories, req: Request): Promise<unknown> {
  const migrationId: unknown = req.body?.migration?.migrationId ?? req.body?.migrationId;
  if (typeof migrationId !== "string" || !/^mig-[a-zA-Z0-9_-]+$/.test(migrationId)) return undefined;
  const operation = await store.journal.operations.get(migrationId.slice(4));
  return operation?.kind === "migrate-user" ? operation.input.fromGatewayId : undefined;
}

async function requireMigratingAgentAnchorScope(
  store: PlatformStateStore, req: Request, res: Response,
  bound: GatewayBinding, slug: string,
): Promise<SharedAgentAnchorScope | null> {
  const uid: unknown = req.body.uid;
  const migrationId: unknown = req.body.migration?.migrationId ?? req.body.migrationId;
  const request = { gatewayId: bound.gatewayId, podUid: bound.podUid, slug, migrationId, expected: req.body.migration };
  const scope = await store.transaction({ label: "fleet-broker.migrating-anchor-scope", readOnly: true }, async tx => {
    const migrationScope = await sharedAgentAnchorMigrationScope(tx, request);
    if (migrationScope || !req.path.endsWith("/read") || request.expected !== undefined ||
        typeof migrationId !== "string" || !migrationId.startsWith("surge-") || !validAnchorUid(uid)) return migrationScope;
    return sharedAssignedSourceSurgeAnchorScope(tx, { ...request, uid });
  });
  if (!scope || (uid !== undefined && uid !== scope.uid) ||
      (req.path.endsWith("/report") && (!req.body.migration || req.body.assignmentEpoch !== scope.assignmentEpoch || req.body.assignmentState !== scope.assignmentState))) {
    res.status(403).json(FORBIDDEN); return null;
  }
  return { ...scope, podName: bound.podName, podUid: bound.podUid };
}

const UNMATCHED_ROUTE_AGENT_ID = "octogee-unmatched-route";
const AGENT_ANCHOR_STORE_ID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/u;
const AGENT_ANCHOR_SCHEMA = /^[a-z_][a-z0-9_]{0,62}$/u;

function agentAnchorBelongsTo(slug: string, agentId: string): boolean {
  if (agentId === UNMATCHED_ROUTE_AGENT_ID) return true;
  const parsed = parseAgentId(agentId);
  return parsed.kind !== "unknown" && parsed.username === slug;
}

function agentAnchorFor(slug: string, value: unknown): FleetBrokerAgentAnchor | null {
  const record = value && typeof value === "object" ? value as Record<string, unknown> : null;
  const agentId = record?.agentId;
  const storeId = record?.storeId;
  const schema = record?.schema;
  if (typeof agentId !== "string" || !agentAnchorBelongsTo(slug, agentId) ||
      typeof storeId !== "string" || !AGENT_ANCHOR_STORE_ID.test(storeId) ||
      typeof schema !== "string" || !AGENT_ANCHOR_SCHEMA.test(schema)) return null;
  return { agentId, storeId, schema };
}

interface AgentAnchorReport {
  anchors: FleetBrokerAgentAnchor[];
  configuredAgentIds: ReadonlySet<string>;
  state: FleetBrokerGatewayStateAnchor | null;
  auxiliary: FleetBrokerAuxiliaryAnchor[];
}

const GATEWAY_STATE_ANCHOR_DOC = "_gateway-state";
const GATEWAY_STATE_KIND = "gateway-state";

function gatewayStateAnchor(value: unknown): FleetBrokerGatewayStateAnchor | null {
  const record = value && typeof value === "object" ? value as Record<string, unknown> : null;
  const storeId = record?.storeId;
  const schema = record?.schema;
  if (typeof storeId !== "string" || !AGENT_ANCHOR_STORE_ID.test(storeId) ||
      typeof schema !== "string" || !AGENT_ANCHOR_SCHEMA.test(schema)) return null;
  return { storeId, schema };
}

const AUXILIARY_FAMILIES = ["workboard", "logbook", "team-reports"] as const;

function auxiliaryAnchor(value: unknown): FleetBrokerAuxiliaryAnchor | null {
  const record = value as Record<string, unknown> | null;
  const identity = gatewayStateAnchor(value);
  if (!identity || !record || !AUXILIARY_FAMILIES.includes(record.family as FleetBrokerAuxiliaryAnchor["family"])) return null;
  return { family: record.family as FleetBrokerAuxiliaryAnchor["family"], ...identity };
}

function reportedAuxiliaryAnchors(value: unknown): FleetBrokerAuxiliaryAnchor[] | null {
  if (value === undefined) return [];
  if (!Array.isArray(value) || value.length > AUXILIARY_FAMILIES.length) return null;
  const parsed = value.map(auxiliaryAnchor);
  if (parsed.some(anchor => !anchor) || new Set(parsed.map(anchor => anchor?.family)).size !== parsed.length ||
      value.some(anchor => Object.keys(anchor).some(key => !["family", "schema", "storeId"].includes(key)))) return null;
  return parsed as FleetBrokerAuxiliaryAnchor[];
}

function agentStoreKey(record: AgentStoreRecord): string {
  if (record.kind === GATEWAY_STATE_KIND) return GATEWAY_STATE_ANCHOR_DOC;
  if (record.kind === "auxiliary") return `_gateway-${record.family}`;
  return record.agentId;
}

function ownsConfiguredAnchor(scope: ConfiguredAgentAnchorScope, record: AgentStoreRecord): boolean {
  if (record.gatewayId !== scope.gatewayId) return false;
  return "ownerAssignmentEpoch" in scope
    ? record.generation === null && record.assignmentEpoch === scope.ownerAssignmentEpoch
    : record.generation === scope.generation;
}

function recordedAuxiliaryAnchor(scope: ConfiguredAgentAnchorScope, record: AgentStoreRecord): FleetBrokerAuxiliaryAnchor | null {
  if (record.kind !== "auxiliary" || !ownsConfiguredAnchor(scope, record)) return null;
  const anchor = auxiliaryAnchor({ family: record.family, storeId: record.storeId, schema: record.schema });
  if (!anchor) throw new AgentAnchorConflictError(agentStoreKey(record));
  return anchor;
}

function recordedGatewayStateAnchor(scope: ConfiguredAgentAnchorScope, record: AgentStoreRecord): FleetBrokerGatewayStateAnchor | null {
  if (record.kind !== GATEWAY_STATE_KIND || !ownsConfiguredAnchor(scope, record)) return null;
  return gatewayStateAnchor(record);
}

function reportedConfiguredAgentIds(body: unknown): Set<string> | null {
  const ids = (body as { configuredAgentIds?: unknown } | null)?.configuredAgentIds;
  if (!Array.isArray(ids) || ids.length === 0 || ids.length > 512) return null;
  if (!ids.every((id): id is string => typeof id === "string" && id.length > 0 && id.length <= 128)) return null;
  return new Set(ids);
}

function reportedAgentAnchors(slug: string, body: unknown): AgentAnchorReport | null {
  const anchors = (body as { anchors?: unknown } | null)?.anchors;
  const reportedState = (body as { state?: unknown } | null)?.state;
  const state = reportedState === undefined ? null : gatewayStateAnchor(reportedState);
  if (reportedState !== undefined && !state) return null;
  const auxiliary = reportedAuxiliaryAnchors((body as { auxiliary?: unknown } | null)?.auxiliary);
  if (!auxiliary) return null;
  const configuredAgentIds = reportedConfiguredAgentIds(body);
  if (!configuredAgentIds || !Array.isArray(anchors) || anchors.length === 0 || anchors.length > 256) return null;
  const parsed = anchors.map((value) => agentAnchorFor(slug, value));
  if (parsed.some((anchor) => anchor === null || !configuredAgentIds.has(anchor.agentId))) return null;
  const seen = new Set<string>();
  for (const anchor of parsed as FleetBrokerAgentAnchor[]) {
    if (seen.has(anchor.agentId)) return null;
    seen.add(anchor.agentId);
  }
  return { anchors: parsed as FleetBrokerAgentAnchor[], configuredAgentIds, state, auxiliary };
}

function recordedAgentAnchor(scope: ConfiguredAgentAnchorScope, record: AgentStoreRecord): FleetBrokerAgentAnchor | null {
  if (record.kind !== "agent" || !ownsConfiguredAnchor(scope, record)) return null;
  return agentAnchorFor(scope.slug, record);
}

function recordedIsolatedSourceMigrationAnchor(slug: string, record: AgentStoreRecord): FleetBrokerAgentAnchor | null {
  if (record.kind !== "agent") return null;
  const id = agentStoreKey(record);
  if (id === UNMATCHED_ROUTE_AGENT_ID || !agentAnchorBelongsTo(slug, id)) return null;
  const anchor = agentAnchorFor(slug, record);
  if (!anchor || anchor.agentId !== id) throw new AgentAnchorConflictError(id);
  return anchor;
}

class AgentAnchorConflictError extends Error {
  constructor(readonly agentId: string) {
    const subject = agentId === GATEWAY_STATE_ANCHOR_DOC ? "the gateway state" : "agent " + agentId;
    super(`${subject} already records a different PostgreSQL store in this allocation`);
    this.name = "AgentAnchorConflictError";
  }
}

function userAgentAnchorPruningAllowed(
  scope: ConfiguredAgentAnchorScope,
  userRecord: Stored<PlatformUserRecord> | null,
  assignment: GatewayAssignment | null,
): boolean {
  return agentAnchorAssignment(scope, assignment)?.assignmentState === "serving" &&
    userRecord?.gateway?.gatewayId === scope.gatewayId && userRecord.slug === scope.slug &&
    userRecord.fences.migration === undefined && !isolatedRuntimeMutationFenced(userRecord);
}

function globalAnchorUnchanged(scope: ConfiguredAgentAnchorScope, record: AgentStoreRecord, report: AgentAnchorReport): boolean {
  if (record.kind === "agent") return false;
  const prior = record.kind === GATEWAY_STATE_KIND ? recordedGatewayStateAnchor(scope, record) : recordedAuxiliaryAnchor(scope, record);
  if (!prior) return true;
  const next = "family" in prior ? report.auxiliary.find(anchor => anchor.family === prior.family) : report.state;
  if (next && (prior.storeId !== next.storeId || prior.schema !== next.schema)) throw new AgentAnchorConflictError(agentStoreKey(record));
  return true;
}

function userAnchorAllocationCurrent(scope: IsolatedRuntimeStateScope, gateway: unknown): boolean {
  const allocation = projectGatewayMutableConfigForGateway(gateway, scope.gatewayId)?.allocation;
  return configuredUserCredentialBootstrapAllowed(gateway, scope) && allocation?.leaseId === scope.leaseId && allocation.generation === scope.generation;
}

function archivedProjectAgentIds(scope: { uid: string; slug: string }, projects: readonly WorkspaceProject[]): Set<string> {
  return new Set(projects.filter(project => {
    return project.ownerUid === scope.uid && projectAgentConfigured(project.agent) &&
      (project.status === "archived" || project.commercialLifecycleStatus === "archived");
  }).map(project => projectAgentId(scope.slug, project.projectSlug)));
}

function checkAssignedIsolatedAnchorCustody(
  scope: AssignedIsolatedAgentAnchorScope,
  existing: readonly AgentStoreRecord[],
  report: AgentAnchorReport,
): void {
  const requested = new Set(report.anchors.map(anchor => anchor.agentId));
  for (const anchor of report.auxiliary) requested.add(`_gateway-${anchor.family}`);
  if (report.state) requested.add(GATEWAY_STATE_ANCHOR_DOC);
  for (const record of existing) {
    const key = agentStoreKey(record);
    if (requested.has(key) && !ownsConfiguredAnchor(scope, record)) throw new AgentAnchorConflictError(key);
  }
}

async function assertConfiguredAnchorCustody(
  tx: PlatformStateRepositories,
  scope: ConfiguredAgentAnchorScope,
  { gateway, existing, report }: { gateway: Stored<GatewayRoot> | null; existing: readonly AgentStoreRecord[]; report: AgentAnchorReport },
  now: number,
): Promise<void> {
  const current = "ownerAssignmentEpoch" in scope
    ? await assignedIsolatedAgentAnchorScopeIsCurrent(tx, scope, now)
    : userAnchorAllocationCurrent(scope, gateway);
  if (!current) throw new SharedAgentAnchorCustodyError("Isolated gateway custody changed before anchor reporting");
  if ("ownerAssignmentEpoch" in scope) checkAssignedIsolatedAnchorCustody(scope, existing, report);
}

async function recordAgentAnchors(
  store: PlatformStateStore,
  scope: ConfiguredAgentAnchorScope,
  report: AgentAnchorReport,
  now: () => number,
): Promise<void> {
  const { anchors, configuredAgentIds, state, auxiliary } = report;
  const reported = new Map(anchors.map((anchor) => [anchor.agentId, anchor]));
  const custody = { gatewayId: scope.gatewayId, recordedAt: now(),
    ...("ownerAssignmentEpoch" in scope
      ? { generation: null, assignmentEpoch: scope.ownerAssignmentEpoch }
      : { generation: scope.generation, assignmentEpoch: null }) };

  await store.transaction({ label: "fleet-broker.record-agent-anchors" }, async (tx) => {
    const [existing, userRecord, assignment, gateway, projects] = await Promise.all([
      tx.users.agentStores.list(scope.uid),
      tx.users.records.get(scope.uid),
      tx.gateways.assignments.get(scope.gatewayId, scope.uid),
      tx.gateways.roots.get(scope.gatewayId),
      tx.workspaces.projects.list(scope.slug),
    ]);
    if (hasFreshRuntimeStoreFence(userRecord)) throw new SharedAgentAnchorCustodyError("Fresh runtime store restore is fenced");
    await assertConfiguredAnchorCustody(tx, scope, { gateway, existing, report }, now());
    const canPrune = userAgentAnchorPruningAllowed(scope, userRecord, assignment);
    const archived = archivedProjectAgentIds(scope, projects);
    const pruned: string[] = [];
    for (const record of existing) {
      if (globalAnchorUnchanged(scope, record, report)) continue;
      const prior = recordedAgentAnchor(scope, record);
      if (!prior) continue;
      const next = reported.get(prior.agentId);
      if (!configuredAgentIds.has(prior.agentId)) {
        if (canPrune && !archived.has(prior.agentId)) pruned.push(agentStoreKey(record));
      } else if (next && (prior.storeId !== next.storeId || prior.schema !== next.schema)) {
        throw new AgentAnchorConflictError(prior.agentId);
      }
    }
    for (const key of pruned) await tx.users.agentStores.delete(scope.uid, key);
    for (const anchor of anchors) {
      await tx.users.agentStores.put(scope.uid, { kind: "agent", ...anchor, ...custody });
    }
    for (const anchor of auxiliary) {
      await tx.users.agentStores.put(scope.uid, { kind: "auxiliary", ...anchor, ...custody });
    }
    if (state) {
      await tx.users.agentStores.put(scope.uid, { kind: GATEWAY_STATE_KIND, ...state, ...custody });
    }
  });
}

function recordedSharedAgentAnchor(scope: SharedAgentAnchorScope, record: AgentStoreRecord): FleetBrokerAgentAnchor | null {
  const id = agentStoreKey(record);
  if (id === UNMATCHED_ROUTE_AGENT_ID || !agentAnchorBelongsTo(scope.slug, id)) return null;
  const anchor = agentAnchorFor(scope.slug, record);
  if (!anchor || anchor.agentId !== id || (scope.assignmentState === "quiescing" && !scope.migration &&
      (record.gatewayId !== scope.gatewayId || record.assignmentEpoch !== scope.assignmentEpoch))) {
    throw new AgentAnchorConflictError(id);
  }
  return anchor;
}

class SharedAgentAnchorCustodyError extends Error {}

function anchorCustodyGateway(scope: SharedAgentAnchorScope): string {
  return scope.migration?.sourceGatewayId ?? scope.gatewayId;
}

function unconfiguredSharedAgentAnchors(scope: SharedAgentAnchorScope, existing: readonly AgentStoreRecord[], configuredAgentIds: ReadonlySet<string>) {
  if (scope.assignmentState !== "serving" || scope.migration) return [];
  return existing.filter((record) => {
    const prior = recordedSharedAgentAnchor(scope, record);
    return prior && !configuredAgentIds.has(prior.agentId);
  });
}

function sharedAgentAnchorCustodyMatches(current: Pick<SharedAgentAnchorScope, "uid" | "assignmentEpoch" | "assignmentState"> | null, scope: SharedAgentAnchorScope): boolean {
  return [current?.uid === scope.uid, current?.assignmentEpoch === scope.assignmentEpoch, current?.assignmentState === scope.assignmentState].every(Boolean);
}

function sharedAnchorMigrationBound(scope: SharedAgentAnchorScope): boolean {
  return scope.migration !== undefined || scope.sourceSurge !== undefined;
}

async function recheckSharedAnchorMigration(tx: PlatformStateRepositories, scope: SharedAgentAnchorScope) {
  const migration = scope.sourceSurge ?? scope.migration;
  if (!migration) return null;
  const request = { gatewayId: scope.gatewayId, podUid: scope.podUid, slug: scope.slug, migrationId: migration.migrationId, expected: migration };
  const current = await (scope.sourceSurge ? sharedAssignedSourceSurgeAnchorScope(tx, { ...request, uid: scope.uid }) : sharedAgentAnchorMigrationScope(tx, request));
  if (!current) return null;
  const builderToShared = "builderToShared" in current ? current.builderToShared : undefined;
  return builderToShared === scope.builderToShared ? current : null;
}

function assertSharedAnchorUpdates(
  scope: SharedAgentAnchorScope, anchors: AgentAnchorReport["anchors"], byKey: ReadonlyMap<string, AgentStoreRecord>,
): void {
  for (const anchor of anchors) {
    const record = byKey.get(anchor.agentId);
    const prior = record ? recordedSharedAgentAnchor(scope, record) : null;
    if ((prior && (prior.storeId !== anchor.storeId || prior.schema !== anchor.schema)) ||
        (!prior && scope.assignmentState !== "serving")) throw new AgentAnchorConflictError(anchor.agentId);
  }
}

async function recordSharedAgentAnchors(
  store: PlatformStateStore,
  scope: SharedAgentAnchorScope,
  { anchors, configuredAgentIds }: AgentAnchorReport,
  recordedAt: number,
): Promise<void> {
  await store.transaction({ label: "fleet-broker.record-shared-agent-anchors" }, async (tx) => {
    const [gateway, userRecord, assignment, existing, projects] = await Promise.all([
      tx.gateways.roots.get(scope.gatewayId), tx.users.records.get(scope.uid),
      tx.gateways.assignments.get(scope.gatewayId, scope.uid), tx.users.agentStores.list(scope.uid),
      tx.workspaces.projects.list(scope.slug),
    ]);
    if (hasFreshRuntimeStoreFence(userRecord)) throw new SharedAgentAnchorCustodyError("Fresh runtime store restore is fenced");
    const current = sharedAnchorMigrationBound(scope)
      ? await recheckSharedAnchorMigration(tx, scope)
      : sharedAgentAnchorScopeCurrent(scope, gateway, userRecord, assignment);
    if (!sharedAgentAnchorCustodyMatches(current, scope)) {
      throw new SharedAgentAnchorCustodyError("Shared agent anchor custody changed before reporting");
    }
    const byKey = new Map(existing.map((record) => [agentStoreKey(record), record]));
    assertSharedAnchorUpdates(scope, anchors, byKey);
    const archived = archivedProjectAgentIds(scope, projects);
    for (const record of unconfiguredSharedAgentAnchors(scope, existing, configuredAgentIds)) {
      if (!archived.has(agentStoreKey(record))) await tx.users.agentStores.delete(scope.uid, agentStoreKey(record));
    }
    for (const anchor of anchors) {
      await tx.users.agentStores.put(scope.uid, {
        kind: "agent", ...anchor, gatewayId: anchorCustodyGateway(scope), generation: byKey.get(anchor.agentId)?.generation ?? null,
        assignmentEpoch: scope.assignmentEpoch, recordedAt,
      });
    }
  });
}

async function readScopedAgentAnchors(
  store: PlatformStateStore, scope: AgentAnchorScope, now: () => number,
): Promise<FleetBrokerAgentAnchors | null> {
  const migrating = "assignmentEpoch" in scope ? sharedAnchorMigrationBound(scope) : scope.sourceMigration;
  if (!migrating && !("ownerAssignmentEpoch" in scope)) {
    return buildAgentAnchorReadResponse(scope, await store.users.agentStores.list(scope.uid));
  }
  return store.transaction({ label: "fleet-broker.read-agent-anchors", readOnly: true }, async tx => {
    if ("ownerAssignmentEpoch" in scope && !await assignedIsolatedAgentAnchorScopeIsCurrent(tx, scope, now())) return null;
    if ("assignmentEpoch" in scope && (await recheckSharedAnchorMigration(tx, scope))?.uid !== scope.uid) return null;
    const result = buildAgentAnchorReadResponse(scope, await tx.users.agentStores.list(scope.uid));
    if (migrating && result.anchors.some(anchor => parseAgentId(anchor.agentId).kind === "project")) {
      const archived = archivedProjectAgentIds(scope, await tx.workspaces.projects.list(scope.slug));
      const ids = result.anchors.map(anchor => anchor.agentId).filter(id => archived.has(id));
      if (ids.length) result.archivedAgentIds = ids;
    }
    return result;
  });
}

function buildAgentAnchorReadResponse(
  scope: AgentAnchorScope,
  records: readonly AgentStoreRecord[],
): FleetBrokerAgentAnchors {
  if ("assignmentEpoch" in scope) {
    const anchors = records.map((record) => recordedSharedAgentAnchor(scope, record))
      .filter((anchor): anchor is FleetBrokerAgentAnchor => anchor !== null)
      .sort((left, right) => left.agentId.localeCompare(right.agentId));
    return {
      anchors,
      assignment: { uid: scope.uid, epoch: scope.assignmentEpoch, state: scope.assignmentState },
      ...(scope.migration ? { migration: scope.migration } : {}),
      ...(scope.sharedToShared ? { sharedToShared: true } : {}),
      builderToShared: scope.builderToShared,
    };
  }
  if (scope.sourceMigration) {
    const anchors = records
      .map((record) => recordedIsolatedSourceMigrationAnchor(scope.slug, record))
      .filter((anchor): anchor is FleetBrokerAgentAnchor => anchor !== null)
      .sort((left, right) => left.agentId.localeCompare(right.agentId));
    return { anchors };
  }
  const anchors = records
    .map((record) => recordedAgentAnchor(scope, record))
    .filter((anchor): anchor is FleetBrokerAgentAnchor => anchor !== null)
    .sort((left, right) => left.agentId.localeCompare(right.agentId));
  const stateRecord = records.find((record) => record.kind === GATEWAY_STATE_KIND);
  const state = stateRecord ? recordedGatewayStateAnchor(scope, stateRecord) : null;
  const auxiliary = records.map(record => recordedAuxiliaryAnchor(scope, record))
    .filter((anchor): anchor is FleetBrokerAuxiliaryAnchor => anchor !== null)
    .sort((left, right) => AUXILIARY_FAMILIES.indexOf(left.family) - AUXILIARY_FAMILIES.indexOf(right.family));
  return { anchors, ...(state ? { state } : {}), ...(auxiliary.length ? { auxiliary } : {}) };
}

export function installAgentAnchorRoutes(router: Router, deps: ResolvedFleetBrokerRouteDeps): void {
  const { store } = deps;

  router.post("/agent-anchors/report", async (req, res) => {
    if (freshRuntimeStoreRequest(req)) return handleFreshRuntimeStoreRequest(store, req, res, deps.now(), reportedAgentAnchors);
    const scope = await requireAgentAnchorScope(store, req, res, deps.now());
    if (!scope) return;
    const report = reportedAgentAnchors(scope.slug, req.body);
    if (!report || ("assignmentEpoch" in scope && (report.state || report.auxiliary.length > 0 ||
        [...report.configuredAgentIds].some((id) => id === UNMATCHED_ROUTE_AGENT_ID || !agentAnchorBelongsTo(scope.slug, id))))) {
      res.status(400).json({ error: "invalid_agent_anchors" });
      return;
    }
    await runBrokered(res, async () => {
      const recordedAt = deps.now();
      try {
        if ("assignmentEpoch" in scope) await recordSharedAgentAnchors(store, scope, report, recordedAt);
        else await recordAgentAnchors(store, scope, report, deps.now);
      } catch (error) {
        if (error instanceof SharedAgentAnchorCustodyError) { res.status(403).json(FORBIDDEN); return; }
        if (!(error instanceof AgentAnchorConflictError)) throw error;
        logger.error("[fleet-broker] agent anchor conflict refused", {
          gatewayId: scope.gatewayId, slug: scope.slug, agentId: error.agentId,
        });
        res.status(409).json({ error: "agent_anchor_conflict", agentId: error.agentId });
        return;
      }
      res.status(204).end();
    });
  });

  router.post("/agent-anchors/read", async (req, res) => {
    if (freshRuntimeStoreRequest(req)) return handleFreshRuntimeStoreRequest(store, req, res, deps.now());
    const scope = await requireAgentAnchorScope(store, req, res, deps.now());
    if (!scope) return;
    await runBrokered(res, async () => {
      try {
        const result = await readScopedAgentAnchors(store, scope, deps.now);
        if (!result) { res.status(403).json(FORBIDDEN); return; }
        res.json(result);
      } catch (error) {
        if (!(error instanceof AgentAnchorConflictError)) throw error;
        res.status(409).json({ error: "agent_anchor_conflict", agentId: error.agentId });
      }
    });
  });
}

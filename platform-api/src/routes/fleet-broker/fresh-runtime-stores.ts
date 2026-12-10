import type { Request, Response } from "express";
import { isDeepStrictEqual } from "node:util";
import { createHash } from "node:crypto";
import type {
  AgentStoreRecord, FleetRegistryRecord, GatewayRoot, PlatformStateStore, PlatformStateTransaction, Stored,
} from "@octogee/core/platform-state";
import { readDurableRebuildCandidateHome, readSharedRebuildAgentIds, SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID } from "@octogee/core/durable-user-rebuild";
import { readGatewayArtifactInStore } from "@octogee/core/gateway-live-release";
import { guestReleaseInstalled } from "@octogee/core/isolated-gateway-lifecycle";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { activeAgentProjectIds, type FleetBrokerAgentAnchor, type FleetBrokerAuxiliaryAnchor, type FleetBrokerGatewayStateAnchor, type FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { gatewayVmPodName, isGatewayVmImageObservation } from "@octogee/shared/types/glm";
import { isValidUsername, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { boundGateway, FORBIDDEN, type GatewayBinding } from "./auth.js";
import { runBrokered } from "./shared.js";

type Data = Record<string, unknown>;
type StoreRestoreReport = {
  configuredAgentIds: ReadonlySet<string>;
  anchors: FleetBrokerAgentAnchor[];
  state: FleetBrokerGatewayStateAnchor | null;
  auxiliary: FleetBrokerAuxiliaryAnchor[];
};

function record(value: unknown): Data {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Data : {};
}

function targetWriterIsCurrent(
  root: GatewayRoot, runtime: FleetRegistryRecord, bound: GatewayBinding, now: number,
): boolean {
  if (runtime.runtime === "gce-vm") {
    return runtime.vm?.status === "RUNNING" && runtime.vm.instanceId === bound.podUid &&
      bound.podName === gatewayVmPodName(bound.gatewayId, bound.podUid!);
  }
  return clusterWriterIsCurrent(runtime, bound, now) && publishedWriterMatches(root, bound);
}

function publishedWriterMatches(root: GatewayRoot, bound: GatewayBinding): boolean {
  const writer = root.ephemeralWriter;
  return !writer || (!writer.exclusion && writer.podUid === bound.podUid && writer.podName === bound.podName);
}

function clusterWriterIsCurrent(runtime: FleetRegistryRecord, bound: GatewayBinding, now: number): boolean {
  const observed = runtime.kubernetes;
  const pod = observed?.pods?.[0];
  return observed?.status === "ready" && observed.totalPods === 1 && observed.readyPods === 1 &&
    observed.pods?.length === 1 && observed.observedAt <= now && observed.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS &&
    pod?.uid === bound.podUid && pod?.name === bound.podName;
}

function currentTargetProfile(root: GatewayRoot, uid: string, slug: string, bound: GatewayBinding): boolean {
  if (root.retirementClaim || root.runtimeRestartFence || root.desiredStatus !== "running") return false;
  if (root.gatewayClass === "shared") return !root.ownerUid && !root.builderSlug && bound.ownerUid === undefined;
  return root.gatewayClass === "isolated" && root.ownerUid === uid && root.builderSlug === slug &&
    (bound.ownerUid === undefined || bound.ownerUid === uid);
}

function sortedAnchors(anchors: readonly FleetBrokerAgentAnchor[]): FleetBrokerAgentAnchor[] {
  return [...anchors].sort((left, right) => left.agentId.localeCompare(right.agentId));
}

function sourceInventory(records: readonly Stored<AgentStoreRecord>[]): AgentStoreRecord[] {
  return records.map(({ revision: _revision, ...record }) => record);
}

function storeKey(record: AgentStoreRecord): string {
  if (record.kind === "agent") return record.agentId;
  return record.kind === "gateway-state" ? "_gateway-state" : `_gateway-${record.family}`;
}

function sourceIdentityRepeated(
  current: readonly { storeId: string; schema: string }[], previous: readonly AgentStoreRecord[],
): boolean {
  return current.some(anchor => previous.some(source => source.storeId === anchor.storeId || source.schema === anchor.schema)) ||
    new Set(current.map(anchor => anchor.storeId)).size !== current.length ||
    new Set(current.map(anchor => anchor.schema)).size !== current.length;
}

function exactReport(
  report: StoreRestoreReport, roster: readonly string[], isolated: boolean,
): boolean {
  return isDeepStrictEqual(sortedAnchors(report.anchors).map(anchor => anchor.agentId), roster) &&
    isDeepStrictEqual([...report.configuredAgentIds].sort(), roster) &&
    (isolated ? report.state !== null : report.state === null && !report.auxiliary.length);
}

type FreshRuntimeStoreResult = { status: 403 | 409 } | {
  status: 200; anchors: FleetBrokerAgentAnchor[]; sourceAnchorFingerprints: string[]; freshRuntimeStoreState: "new" | "staging" | "bound";
  transcriptSources: FleetBrokerAgentAnchor[];
} | { status: 204 };

export function freshRuntimeStoreRequest(req: Request): boolean {
  return req.body?.freshRuntimeStoreRestore !== undefined;
}

interface FreshStoreScope {
  uid: string;
  slug: string;
  migrationId: string;
  attemptId: string;
  assignmentEpoch: number;
  configuredAgentIds: unknown;
}

function readFreshStoreScope(body: Data): FreshStoreScope | null {
  const { uid, slug, configuredAgentIds } = body;
  const { migrationId, attemptId, assignmentEpoch } = record(body.freshRuntimeStoreRestore);
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
      typeof slug !== "string" || !isValidUsername(slug)) return null;
  if (!validMigrationId(migrationId) || typeof attemptId !== "string" || !attemptId || attemptId.length > 256 ||
      typeof assignmentEpoch !== "number" || !Number.isSafeInteger(assignmentEpoch) || assignmentEpoch < 0) return null;
  return { uid, slug, migrationId, attemptId, assignmentEpoch, configuredAgentIds };
}

function validMigrationId(value: unknown): value is string {
  return typeof value === "string" && value.length <= 200 && /^mig-[A-Za-z0-9_-]+$/.test(value);
}

function validFreshStorePlacement(
  placement: {
    operation: Awaited<ReturnType<PlatformStateTransaction["journal"]["operations"]["get"]>>;
    user: Awaited<ReturnType<PlatformStateTransaction["users"]["records"]["get"]>>;
    assignment: Awaited<ReturnType<PlatformStateTransaction["gateways"]["assignments"]["get"]>>;
  },
  scope: FreshStoreScope, bound: GatewayBinding,
): boolean {
  const { operation, user, assignment } = placement;
  const { uid, slug, attemptId, assignmentEpoch, migrationId } = scope;
  const operationId = migrationId.slice(4);
  if (operation?.kind !== "migrate-user" || operation.status !== "running" || typeof operation.startedAt !== "number") return false;
  const fromGatewayId = operation.input.fromGatewayId;
  const intent = record(operation.restoreAttempt);
  const fence = record(user?.fences.restoreFence);
  const identity = { uid, slug, operationId, attemptId, assignmentEpoch, fromGatewayId, gatewayId: bound.gatewayId, phase: "dispatched",
    claimStartedAt: operation.startedAt, freshRuntimeStores: true };
  return [
    operation.input.uid === uid, operation.input.userSlug === slug, operation.input.toGatewayId === bound.gatewayId,
    typeof fromGatewayId === "string", fromGatewayId !== bound.gatewayId,
    Object.entries(identity).every(([key, value]) => intent[key] === value && fence[key] === value),
    user?.slug === slug, assignment?.slug === slug, assignment?.updatedByOperationId === operationId,
    assignment?.epoch === assignmentEpoch,
  ].every(Boolean);
}

function admittedFreshStoreMode(
  operation: NonNullable<Awaited<ReturnType<PlatformStateTransaction["journal"]["operations"]["get"]>>>,
  mirrorGatewayId: string | null | undefined, state: string | undefined, bound: GatewayBinding, root: GatewayRoot,
): boolean {
  if (operation.input.durableRebuild === true) {
    if (operation.cutoverCommittedAt !== undefined || state !== "migrating" || mirrorGatewayId !== operation.input.fromGatewayId) return false;
    return root.gatewayClass === "shared"
      ? operation.origin === "automatic" && operation.input.source === "continuous-placement-policy"
      : operation.input.targetInstanceId === bound.podUid;
  }
  return root.gatewayClass === "shared" && operation.input.durableRecovery === true && typeof operation.cutoverCommittedAt === "number" &&
    mirrorGatewayId === bound.gatewayId && state === "serving" &&
    record(record(operation.restoreAttempt).freshPreflight).targetPodUid === bound.podUid;
}

async function freshStoreSourceExcluded(tx: PlatformStateTransaction, scope: FreshStoreScope, bound: GatewayBinding,
  operation: NonNullable<Awaited<ReturnType<PlatformStateTransaction["journal"]["operations"]["get"]>>>,
): Promise<boolean> {
  if (operation.input.durableRebuild !== true) {
    return !await tx.gateways.assignments.get(operation.input.fromGatewayId as string, scope.uid);
  }
  const assignments = await tx.gateways.assignments.listForUid(scope.uid);
  const source = assignments.find(row => row.gatewayId === operation.input.fromGatewayId && row.gatewayId !== bound.gatewayId);
  return assignments.length === 2 && source?.state === "quiescing" && source.slug === scope.slug &&
    source.epoch === operation.input.expectedSourceEpoch && source.updatedByOperationId === operation.id;
}

function pinnedRuntimeIsCurrent(root: GatewayRoot, runtime: FleetRegistryRecord, pinned: Data): boolean {
  return typeof pinned.release === "number" && typeof pinned.openclawSourceSha === "string" &&
    root.liveRelease === pinned.release && root.desiredRelease === pinned.release &&
    runtime.release === pinned.release && runtime.openclawHealthyBuild === pinned.openclawSourceSha;
}

type RestorePlacement = NonNullable<Awaited<ReturnType<typeof readFreshBlobRestore>>>;

function plannedRestoreCustodyMatches(placement: Pick<RestorePlacement, "operation" | "user">, runtime: FleetRegistryRecord): boolean {
  const { operation, user } = placement;
  const intent = record(operation.restoreAttempt);
  const fence = record(user?.fences.restoreFence);
  const pinned = record(intent.targetRelease);
  const candidate = readDurableRebuildCandidateHome(runtime);
  const lease = user?.activationLease;
  const leaseScope = lease ? { leaseId: lease.leaseId, generation: lease.generation, status: lease.status,
    targetGatewayId: lease.targetGatewayId ?? null } : null;
  return [
    candidate?.phase === "preparing", candidate?.uid === operation.input.uid,
    candidate?.sourceGatewayId === operation.input.fromGatewayId, candidate?.sourceAssignmentEpoch === operation.input.expectedSourceEpoch,
    candidate?.instanceId === runtime.vm?.instanceId, candidate?.home,
    isDeepStrictEqual(candidate?.home, record(intent.durableRebuildHomePromotion).targetHome),
    isDeepStrictEqual(candidate?.targetRelease, pinned), isDeepStrictEqual(operation.input.targetRelease, pinned),
    isDeepStrictEqual(fence.targetRelease, pinned), isDeepStrictEqual(intent.rebuildActivationScope, leaseScope),
    isDeepStrictEqual(fence.rebuildActivationScope, leaseScope),
    typeof intent.expectedSystemConfigCommit === "string", intent.expectedSystemConfigCommit === fence.expectedSystemConfigCommit,
  ].every(Boolean);
}

function currentCandidateImageObservation(runtime: FleetRegistryRecord, now: number) {
  const { vm, vmImages } = runtime;
  if (runtime.runtime !== "gce-vm" || !vm?.instanceId || !vm.startedAt || !isGatewayVmImageObservation(vmImages) ||
      vmImages.observedAt > now || vmImages.observedAt < now - GATEWAY_UNREACHABLE_AFTER_MS) return null;
  return { instanceId: vm.instanceId, startedAt: vm.startedAt, vmImages };
}

async function plannedRuntimeIsCurrent(
  tx: PlatformStateTransaction, root: GatewayRoot, runtime: FleetRegistryRecord,
  placement: Pick<RestorePlacement, "operation" | "user">, now: number,
): Promise<boolean> {
  if (root.gatewayClass === "shared") return plannedSharedRuntimeIsCurrent(tx, root, runtime, placement);
  const pinned = record(placement.operation.restoreAttempt?.targetRelease);
  const { release, openclawSourceSha, payloadHash } = pinned;
  const image = currentCandidateImageObservation(runtime, now);
  if (!image || typeof release !== "number" || root.liveRelease !== release ||
      root.desiredRelease !== release || runtime.release !== release ||
      (runtime.openclawHealthyBuild !== undefined && runtime.openclawHealthyBuild !== openclawSourceSha) ||
      !plannedRestoreCustodyMatches(placement, runtime)) return false;
  const payload = await readGatewayArtifactInStore(tx, root.gatewayId, release);
  return payload !== null && payload.openclawSourceSha === openclawSourceSha && releasePayloadHash(payload) === payloadHash &&
    guestReleaseInstalled(payload, image.instanceId, image.vmImages, image.startedAt);
}

async function plannedSharedRuntimeIsCurrent(
  tx: PlatformStateTransaction, root: GatewayRoot, runtime: FleetRegistryRecord,
  { operation, user }: Pick<RestorePlacement, "operation" | "user">,
): Promise<boolean> {
  if (!user?.slug || runtime.runtime !== "cluster") return false;
  const target = runtime.kubernetes?.pods?.[0];
  const intent = record(operation.restoreAttempt);
  const fence = record(user.fences.restoreFence);
  const scope = record(operation.input.plannedSharedRestore);
  const pinned = record(intent.targetRelease);
  const { release } = pinned;
  const exclusion = record(intent.sharedSourceExclusion);
  const lease = user.activationLease;
  const leaseScope = lease ? { leaseId: lease.leaseId, generation: lease.generation, status: lease.status,
    targetGatewayId: lease.targetGatewayId ?? null } : null;
  if (typeof release !== "number" || ![
    typeof target?.uid === "string", scope.targetPodUid === target?.uid, scope.targetPodName === target?.name,
    isDeepStrictEqual(scope, intent.plannedSharedRestore), isDeepStrictEqual(scope, fence.plannedSharedRestore),
    isDeepStrictEqual(fence.sharedSourceExclusion, exclusion), exclusion.podUid === operation.input.sourcePodUid,
    typeof exclusion.podUid === "string", exclusion.podUid !== scope.targetPodUid,
    isDeepStrictEqual(pinned, operation.input.targetRelease), isDeepStrictEqual(pinned, fence.targetRelease),
    isDeepStrictEqual(intent.rebuildActivationScope, leaseScope), isDeepStrictEqual(fence.rebuildActivationScope, leaseScope),
    typeof intent.expectedSystemConfigCommit === "string", intent.expectedSystemConfigCommit === fence.expectedSystemConfigCommit,
    /^[a-f0-9]{40}$/.test(String(intent.expectedSystemConfigCommit)), pinnedRuntimeIsCurrent(root, runtime, pinned),
  ].every(Boolean)) return false;
  const [artifact, roster] = await Promise.all([
    readGatewayArtifactInStore(tx, root.gatewayId, release),
    readSharedRebuildAgentIds(tx, user.uid, user.slug),
  ]);
  const custody = freshSharedExclusionMatches(intent, exclusion, roster);
  return Boolean(artifact && [artifact.openclawSourceSha === pinned.openclawSourceSha,
    releasePayloadHash(artifact) === pinned.payloadHash, custody].every(Boolean));
}

function freshSharedExclusionMatches(intent: Data, exclusion: Data, roster: readonly string[]) {
  const { sourceAnchors } = record(intent.freshRuntimeStoreReceipt);
  if (sourceAnchors !== undefined && !Array.isArray(sourceAnchors)) return false;
  const archivedAgents = (sourceAnchors ?? []).flatMap(value => {
    const anchor = record(value);
    return anchor.kind === "agent" && anchor.agentId !== SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID ? [anchor.agentId] : [];
  });
  return isDeepStrictEqual(exclusion.excludedAgentIds, [...new Set([...roster, ...archivedAgents])].sort());
}

export async function readFreshRebuildRestoreSubject(
  store: PlatformStateStore, bound: GatewayBinding, slug: string, expected?: FleetBrokerUserRestoreAuthority,
): Promise<string | null> {
  return store.transaction({ label: "fleet-broker.fresh-rebuild-blob-read", readOnly: true }, async tx => {
    const runtime = await tx.fleetRegistry.get(bound.gatewayId);
    return runtime ? freshRebuildRestoreSubject(tx, bound, slug, runtime, expected) : null;
  });
}

function matchesSnapshotRestoreAuthority(restore: RestorePlacement, expected: FleetBrokerUserRestoreAuthority): boolean {
  const { operation, scope } = restore;
  const intent = record(operation.restoreAttempt);
  return expected.uid === scope.uid && expected.slug === scope.slug && expected.migrationId === scope.migrationId &&
    expected.attemptId === scope.attemptId && expected.assignmentEpoch === scope.assignmentEpoch &&
    expected.operationId === operation.id && expected.claimStartedAt === operation.startedAt &&
    expected.dispatchedAt === intent.dispatchedAt && expected.expectedSystemConfigCommit === intent.expectedSystemConfigCommit &&
    (intent.dispatchClaimStartedAt === undefined || expected.dispatchClaimStartedAt === intent.dispatchClaimStartedAt);
}

async function freshRebuildRestoreSubject(
  tx: PlatformStateTransaction, bound: GatewayBinding, slug: string, runtime: FleetRegistryRecord, expected?: FleetBrokerUserRestoreAuthority,
): Promise<string | null> {
  const root = await tx.gateways.roots.get(bound.gatewayId);
  if (!root || !bound.podUid) return null;
  const uid = root.gatewayClass === "shared" ? (await tx.users.records.findBySlug(slug))?.uid : root.ownerUid;
  const now = Date.now();
  if (!uid || ![currentTargetProfile(root, uid, slug, bound), targetWriterIsCurrent(root, runtime, bound, now)].every(Boolean)) return null;
  const restore = await readFreshBlobRestore(tx, bound, uid, slug);
  if (!restore || (expected && !matchesSnapshotRestoreAuthority(restore, expected))) return null;
  const { operation, user, assignment, scope } = restore;
  if (![operation.input.durableRebuild === true, admittedFreshStoreMode(operation, user?.gateway?.gatewayId, assignment?.state, bound, root),
    await plannedRuntimeIsCurrent(tx, root, runtime, restore, now)].every(Boolean)) return null;
  return await freshStoreSourceExcluded(tx, scope, bound, operation) ? uid : null;
}

const FRESH_RESTORE_GIT_ACTIONS = new Set([
  "GET /internal/gitea/user-pubkeys",
  "GET /internal/gitea/repo-exists",
  "POST /internal/gitea/ensure-user",
  "POST /internal/gitea/ensure-project-coach-repo",
  "POST /internal/gitea/http-token",
]);

export async function readHeldBuilderGitAccess(
  store: PlatformStateStore, bound: GatewayBinding, slug: string, action: string,
): Promise<"ordinary" | "restore" | "denied"> {
  return store.transaction({ label: "fleet-broker.held-builder-git-access", readOnly: true }, async tx => {
    const runtime = await tx.fleetRegistry.get(bound.gatewayId);
    if (!runtime || readDurableRebuildCandidateHome(runtime)?.phase !== "preparing") return "ordinary";
    if (!FRESH_RESTORE_GIT_ACTIONS.has(action)) return "denied";
    return await freshRebuildRestoreSubject(tx, bound, slug, runtime) ? "restore" : "denied";
  });
}

async function readFreshBlobRestore(tx: PlatformStateTransaction, bound: GatewayBinding, uid: string, slug: string) {
  const user = await tx.users.records.get(uid);
  const fence = record(user?.fences.restoreFence);
  const scope = readFreshStoreScope({ uid, slug, freshRuntimeStoreRestore: {
    migrationId: `mig-${fence.operationId}`, attemptId: fence.attemptId, assignmentEpoch: fence.assignmentEpoch,
  } });
  if (!scope) return null;
  const [operation, assignment] = await Promise.all([
    tx.journal.operations.get(scope.migrationId.slice(4)), tx.gateways.assignments.get(bound.gatewayId, uid),
  ]);
  if (!operation || !validFreshStorePlacement({ operation, user, assignment }, scope, bound)) return null;
  return { operation, user, assignment, scope };
}

interface FreshStoreTransaction {
  tx: PlatformStateTransaction;
  scope: FreshStoreScope;
  bound: GatewayBinding;
  now: number;
  report: StoreRestoreReport | null | undefined;
}

async function transactFreshRuntimeStores(params: FreshStoreTransaction): Promise<FreshRuntimeStoreResult> {
  const { tx, scope, bound, now } = params;
  const { uid, slug } = scope;
  const operationId = scope.migrationId.slice(4);
  const [operation, user, assignment, root, runtime, stores, projects] = await Promise.all([
    tx.journal.operations.get(operationId), tx.users.records.get(uid),
    tx.gateways.assignments.get(bound.gatewayId, uid), tx.gateways.roots.get(bound.gatewayId),
    tx.fleetRegistry.get(bound.gatewayId), tx.users.agentStores.list(uid), collectStoredProjectAgentStates(tx, uid, slug),
  ]);
  if (!operation || !root || !runtime || !validFreshStorePlacement({ operation, user, assignment }, scope, bound) ||
      !admittedFreshStoreMode(operation, user?.gateway?.gatewayId, assignment?.state, bound, root) ||
      !currentTargetProfile(root, uid, slug, bound) || !targetWriterIsCurrent(root, runtime, bound, now)) return { status: 403 };
  const intent = record(operation.restoreAttempt);
  const pinnedRuntime = operation.input.durableRebuild === true
    ? await plannedRuntimeIsCurrent(tx, root, runtime, { operation, user }, now)
    : pinnedRuntimeIsCurrent(root, runtime, record(intent.targetRelease));
  if (!pinnedRuntime) return { status: 403 };
  if (!await freshStoreSourceExcluded(tx, scope, bound, operation)) return { status: 403 };
  const roster = [workspaceDefaultAgentId(slug), ...[...activeAgentProjectIds(projects)].map(projectId => projectAgentId(slug, projectId))].sort();
  const patchReceipt = (updated: Data) => tx.journal.operations.patch(operationId,
    { restoreAttempt: { ...intent, freshRuntimeStoreReceipt: updated } },
    { revision: operation.revision, status: ["running"], startedAt: operation.startedAt as number });
  return updateFreshStoreReceipt(params, { root, roster, stores, patchReceipt, intent, input: operation.input });
}

function transcriptInventory(
  { root, roster, input }: FreshStoreReceiptInput, source: readonly AgentStoreRecord[],
): FleetBrokerAgentAnchor[] | null {
  // Only planned moves within the same database principal can read the frozen source.
  if (input.durableRebuild !== true || (root.gatewayClass === "isolated" && input.sourcePodUid)) return [];
  const sources: FleetBrokerAgentAnchor[] = [];
  for (const row of source) {
    if (row.kind !== "agent" || !roster.includes(row.agentId)) continue;
    if (row.gatewayId !== input.fromGatewayId ||
        (row.assignmentEpoch !== null && row.assignmentEpoch !== input.expectedSourceEpoch)) return null;
    sources.push({ agentId: row.agentId, schema: row.schema, storeId: row.storeId });
  }
  return isDeepStrictEqual(sources.map(row => row.agentId).sort(), roster) ? sources : null;
}

type FreshStoreReceiptInput = {
  input: Data;
  root: GatewayRoot;
  roster: string[];
  stores: readonly Stored<AgentStoreRecord>[];
  patchReceipt: (receipt: Data) => Promise<unknown>;
  intent: Data;
};

async function updateFreshStoreReceipt(params: FreshStoreTransaction, context: FreshStoreReceiptInput): Promise<FreshRuntimeStoreResult> {
  const { root, roster, stores, patchReceipt, intent } = context;
  const { bound, report, scope: { configuredAgentIds } } = params;
  if (!Array.isArray(configuredAgentIds) || !isDeepStrictEqual([...configuredAgentIds].sort(), roster)) return { status: 409 };
  const receipt = record(intent.freshRuntimeStoreReceipt);
  const reserved = intent.freshRuntimeStoreReceipt !== undefined;
  if (reserved && (receipt.podUid !== bound.podUid || !isDeepStrictEqual(receipt.roster, roster) ||
      !Array.isArray(receipt.sourceAnchors))) return { status: 403 };
  const source = reserved ? receipt.sourceAnchors as AgentStoreRecord[] : sourceInventory(stores);
  if (report) return reserved
    ? bindFreshRuntimeStores(params, { root, report, roster, receipt, stores, source, patchReceipt })
    : { status: 409 };
  return readTranscriptReservation(params, context, source, receipt, reserved);
}

async function readTranscriptReservation(
  { bound, now }: FreshStoreTransaction, context: FreshStoreReceiptInput, source: AgentStoreRecord[], receipt: Data, reserved: boolean,
): Promise<FreshRuntimeStoreResult> {
  const { roster, stores, patchReceipt } = context;
  const sourceAnchorFingerprints = source.flatMap(anchor =>
    ["id:" + anchor.storeId, "schema:" + anchor.schema].map(value => createHash("sha256").update(value).digest("hex")));
  const anchors = Array.isArray(receipt.anchors) ? receipt.anchors as FleetBrokerAgentAnchor[] : undefined;
  const transcriptSources = anchors ? [] : transcriptInventory(context, source);
  if (!transcriptSources || (!anchors && reserved && !isDeepStrictEqual(sourceInventory(stores), source))) return { status: 409 };
  if (!reserved) {
    await patchReceipt({ podUid: bound.podUid, roster, sourceAnchors: source, reservedAt: now });
    return { status: 200, anchors: [], sourceAnchorFingerprints, transcriptSources, freshRuntimeStoreState: "new" };
  }
  return { status: 200, anchors: anchors ?? [], sourceAnchorFingerprints, transcriptSources, freshRuntimeStoreState: anchors ? "bound" : "staging" };
}

async function bindFreshRuntimeStores(
  { tx, scope, bound, now }: FreshStoreTransaction,
  { root, report, roster, receipt, stores, source, patchReceipt }: {
    root: GatewayRoot; report: StoreRestoreReport; roster: string[]; receipt: Data;
    stores: readonly Stored<AgentStoreRecord>[]; source: AgentStoreRecord[];
    patchReceipt: (receipt: Data) => Promise<unknown>;
  },
): Promise<FreshRuntimeStoreResult> {
  if (!exactReport(report, roster, root.gatewayClass === "isolated")) return { status: 409 };
  const anchors = sortedAnchors(report.anchors);
  const all = [...anchors, ...report.auxiliary, ...(report.state ? [report.state] : [])];
  if (sourceIdentityRepeated(all, source)) return { status: 409 };
  const auxiliary = [...report.auxiliary].sort((left, right) => left.family.localeCompare(right.family));
  if (receipt.anchors !== undefined) {
    return isDeepStrictEqual(receipt.anchors, anchors) && isDeepStrictEqual(receipt.state, report.state) &&
      isDeepStrictEqual(receipt.auxiliary, auxiliary) ? { status: 204 } : { status: 409 };
  }
  if (!isDeepStrictEqual(sourceInventory(stores), source)) return { status: 409 };
  const custodian = { gatewayId: bound.gatewayId, generation: root.allocation?.generation ?? null,
    assignmentEpoch: scope.assignmentEpoch, recordedAt: now };
  for (const anchor of source) await tx.users.agentStores.delete(scope.uid, storeKey(anchor));
  for (const anchor of anchors) await tx.users.agentStores.put(scope.uid, { kind: "agent", ...anchor, ...custodian });
  for (const anchor of auxiliary) await tx.users.agentStores.put(scope.uid, { kind: "auxiliary", ...anchor, ...custodian });
  if (report.state) await tx.users.agentStores.put(scope.uid, { kind: "gateway-state", ...report.state, ...custodian });
  await patchReceipt({ ...receipt, anchors, auxiliary, state: report.state, boundAt: now });
  return { status: 204 };
}

export async function handleFreshRuntimeStoreRequest(
  store: PlatformStateStore, req: Request, res: Response, now: number,
  parseReport?: (slug: string, body: unknown) => StoreRestoreReport | null,
): Promise<void> {
  const bound = boundGateway(req, res);
  if (!bound) return;
  const scope = readFreshStoreScope(record(req.body));
  if (!scope || !bound.podUid || !bound.podName) { res.status(403).json(FORBIDDEN); return; }
  const report = parseReport?.(scope.slug, req.body);
  if (parseReport && !report) { res.status(400).json({ error: "invalid_agent_anchors" }); return; }
  await runBrokered(res, async () => {
    const result = await store.transaction<FreshRuntimeStoreResult>(
      { label: "fleet-broker.fresh-runtime-stores" }, tx => transactFreshRuntimeStores({ tx, scope, bound, now, report }));
    if (result.status === 200) {
      res.json({ anchors: result.anchors, freshRuntimeStoreState: result.freshRuntimeStoreState,
        sourceAnchorFingerprints: result.sourceAnchorFingerprints, transcriptSources: result.transcriptSources });
    } else if (result.status === 204) {
      res.status(204).end();
    } else {
      res.status(result.status).json(result.status === 403 ? FORBIDDEN : { error: "fresh_runtime_store_conflict" });
    }
  });
}

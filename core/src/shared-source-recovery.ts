import { projectAgentId } from "@octogee/shared/types/identity";
import { projectAgentConfigured } from "@octogee/shared/types/project";
import { agentIdBelongsToSlug } from "@octogee/shared/types/agent-models";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { isDeepStrictEqual } from "node:util";
import { operationAuditMutationFingerprint } from "./operation-audit.js";
import { CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, hasNoPlacementEffects, sharedPlacementReplacementReady } from "./placement-migrations.js";
import type { AgentStoreRecord, PlatformUserRecord } from "./platform-state/users.js";
import type { GatewayAssignment, GatewayRoot } from "./platform-state/gateways.js";
import type { OperationRecord } from "./platform-state/operations.js";
import type { PlatformStateTransaction, Stored, UntypedRecord } from "./platform-state/store.js";
import type { WorkspaceProject } from "./platform-state/workspaces.js";

export interface SourceRecoveryAssignment { uid: string; slug: string; agentId: string; assignmentEpoch: number; assignment: GatewayAssignment }
export interface SourceRecoveryAgentStore { uid: string; slug: string; assignmentEpoch: number; agentId: string; storeId: string; schema: string }
export interface SharedSourceRecoveryAuthority { schedulerStateRecovery: true; postgresAgentStores: SourceRecoveryAgentStore[]; root: UntypedRecord; assignments: SourceRecoveryAssignment[] }
export class SharedSourceRecoveryConflict extends Error {}
const UNMATCHED_ROUTE_AGENT_ID = "octogee-unmatched-route";
const STORE_ID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const SCHEMA_PATTERN = /^[a-z_][a-z0-9_]{0,62}$/;
const SOURCE_CAPABILITY_FAILURE = "automatic Shared durable rebuild pending: status 503: Shared source does not attest durable exclusion receipt support";
const conflict = (message: string): never => { throw new SharedSourceRecoveryConflict(message); };

function rootIdentity(root: GatewayRoot): UntypedRecord {
  return Object.fromEntries((["gatewayId", "gatewayClass", "ownerUid", "builderSlug", "desiredStatus", "desiredRelease", "liveRelease", "latestRelease"] as const)
    .map(key => [key, root[key]]));
}
function validRoot(root: Stored<GatewayRoot> | null, gatewayId: string): root is Stored<GatewayRoot> {
  return root !== null && [root.gatewayId === gatewayId, root.gatewayClass === "shared", root.ownerUid === null, root.builderSlug === null,
    root.allocation == null, root.retirementClaim == null, ["running", "draining"].includes(root.desiredStatus),
    Number.isSafeInteger(root.liveRelease), (root.liveRelease ?? 0) > 0, root.liveRelease === root.desiredRelease].every(Boolean);
}
function capturedAssignment(stored: Stored<GatewayAssignment>): GatewayAssignment {
  const { revision: _revision, ...assignment } = stored;
  return assignment;
}
function assignmentIdentity(stored: Stored<GatewayAssignment>): SourceRecoveryAssignment {
  const assignment = capturedAssignment(stored), slug = assignment.slug;
  if (assignment.state !== "serving" || !/^[a-z0-9][a-z0-9-]*$/.test(slug)) conflict("source recovery assignment is unavailable");
  return { uid: assignment.uid, slug, agentId: `octogee-${slug}-coach`, assignmentEpoch: assignment.epoch, assignment };
}
function userMatches(user: Stored<PlatformUserRecord> | undefined, identity: SourceRecoveryAssignment, gatewayId: string): boolean {
  return user !== undefined && [user.slug === identity.slug, user.gateway?.gatewayId === gatewayId, user.openclaw.status === "complete",
    user.fences.migration === undefined, user.fences.restoreFence === undefined, user.fences.sourceTransferFence === undefined].every(Boolean);
}
function liveProjectAgent(project: WorkspaceProject): boolean {
  return projectAgentConfigured(project.agent) && project.status !== "archived" && project.commercialLifecycleStatus !== "archived";
}
function ownedSourceStore(record: AgentStoreRecord, identity: SourceRecoveryAssignment): SourceRecoveryAgentStore {
  if (record.kind !== "agent" || !agentIdBelongsToSlug(record.agentId, identity.slug) || record.gatewayId !== identity.assignment.gatewayId ||
      record.assignmentEpoch !== identity.assignmentEpoch || !STORE_ID_PATTERN.test(record.storeId) || !SCHEMA_PATTERN.test(record.schema)) {
    return conflict("source recovery PostgreSQL anchor custody changed");
  }
  return { uid: identity.uid, slug: identity.slug, assignmentEpoch: identity.assignmentEpoch,
    agentId: record.agentId, storeId: record.storeId, schema: record.schema };
}
function sourceAgentStore(record: AgentStoreRecord): boolean {
  return record.kind !== "gateway-state" && !(record.kind === "agent" && record.agentId === UNMATCHED_ROUTE_AGENT_ID);
}
export async function readPostgresSourceAgentStores(transaction: PlatformStateTransaction, assignments: readonly SourceRecoveryAssignment[]): Promise<SourceRecoveryAgentStore[]> {
  const stores: SourceRecoveryAgentStore[] = [];
  for (const identity of assignments) {
    const [records, projects] = await Promise.all([
      transaction.users.agentStores.list(identity.uid),
      transaction.workspaces.projects.list(identity.slug),
    ]);
    const required = [identity.agentId, ...projects.filter(liveProjectAgent).map(project => projectAgentId(identity.slug, project.projectSlug))];
    const owned = records.filter(sourceAgentStore).map(record => ownedSourceStore(record, identity));
    if (required.some(agentId => !owned.some(store => store.agentId === agentId))) conflict("source recovery PostgreSQL roster is incomplete");
    stores.push(...owned);
  }
  if (new Set(stores.map(store => store.agentId)).size !== stores.length || new Set(stores.map(store => store.storeId)).size !== stores.length ||
      new Set(stores.map(store => store.schema)).size !== stores.length) conflict("source recovery PostgreSQL anchor ownership is ambiguous");
  return stores.sort((a, b) => a.agentId.localeCompare(b.agentId));
}

function operationTouchesSource(row: UntypedRecord, gatewayId: string): boolean {
  return [row.input?.gatewayId, row.input?.fromGatewayId, row.input?.toGatewayId].includes(gatewayId);
}
function ownedSourceFence(root: UntypedRecord, ownerId: string | undefined, assignments: SourceRecoveryAssignment[]): boolean {
  const fence = root.runtimeRestartFence, target = fence?.target;
  return Boolean(ownerId && fence?.kind === "source-recovery" && fence.attemptId === ownerId && fence.auditId === ownerId &&
    fence.gatewayId === root.gatewayId && ["reserved", "dispatched"].includes(fence.phase) && fence.doctor?.requestId === ownerId &&
    isDeepStrictEqual(target?.agents, assignments.map(({ uid, slug, agentId, assignmentEpoch }) => ({ uid, slug, agentId, assignmentEpoch }))));
}
function pristineOutbound(row: UntypedRecord, gatewayId: string, sourceUids: Set<string>): boolean {
  return [row.kind === "migrate-user", row.status === "pending", row.origin === "automatic",
    row.createdBy === "glm-controller-placement-policy", row.startedAt === null, row.completedAt === null,
    row.attempts === undefined || row.attempts === 0, Array.isArray(row.steps) && row.steps.length === 0,
    row.attemptHistory === undefined || (Array.isArray(row.attemptHistory) && row.attemptHistory.length === 0),
    row.input?.fromGatewayId === gatewayId, sourceUids.has(row.input?.uid), typeof row.input?.toGatewayId === "string",
    Boolean(row.input?.toGatewayId), row.input?.toGatewayId !== gatewayId,
    ["cancellationRequestedAt", "cutoverCommittedAt", "restoreAttempt", "schedulerHandoff", "userMigrationV2", "sourceTransferExecution",
      "firstStartedAt", "lastProgressAt", "resumeCount", "lastResumedAt", "error", "output", "rolledBack"]
      .every(key => row[key] === undefined)].every(Boolean);
}
function sourceCapabilityRetry(operation: OperationRecord): boolean {
  const history = operation.attemptHistory ?? [];
  const first = history[0], last = history.at(-1);
  return first !== undefined && last !== undefined && operation.attempts === history.length &&
    operation.firstStartedAt === first.startedAt && operation.lastProgressAt === last.startedAt &&
    operation.output === undefined &&
    operation.error?.startsWith(`attempt ${history.length} failed (transient): ${SOURCE_CAPABILITY_FAILURE}`) === true &&
    history.every((attempt, index) => attempt.attempt === index + 1 && attempt.classification === "transient" &&
      attempt.error === SOURCE_CAPABILITY_FAILURE && attempt.steps.length === 0 &&
      Number.isSafeInteger(attempt.startedAt) && Number.isSafeInteger(attempt.completedAt) &&
      attempt.startedAt >= (history[index - 1]?.completedAt ?? 1) && attempt.completedAt >= attempt.startedAt);
}

function isPendingDrainWithoutEffects(operation: OperationRecord): boolean {
  return operation.kind === "migrate-user" && operation.status === "pending" &&
    operation.origin === "automatic" && operation.createdBy === PLACEMENT_MIGRATION_ACTOR &&
    operation.startedAt === null && operation.completedAt === null && operation.steps.length === 0 &&
    hasNoPlacementEffects(operation);
}

function recoverablePairedDrain(operation: Stored<OperationRecord>, assignment: SourceRecoveryAssignment | undefined,
  gatewayId: string, replacement: string | undefined, sourceUids: Set<string>): boolean {
  if (!assignment || !replacement || !isPendingDrainWithoutEffects(operation)) return false;
  const input = operation.input;
  if (Object.keys(input).length !== 5 || input.source !== CONTINUOUS_PLACEMENT_SOURCE ||
      input.fromGatewayId !== gatewayId || input.toGatewayId !== replacement || input.userSlug !== assignment.slug) return false;
  return operation.id === continuousPlacementMigrationOperationId({ uid: assignment.uid, builderSlug: assignment.slug,
    fromGatewayId: gatewayId, toGatewayId: replacement, sourceAssignmentEpoch: assignment.assignmentEpoch }) &&
    (pristineOutbound(operation, gatewayId, sourceUids) || sourceCapabilityRetry(operation));
}

async function pairedDrainTarget(transaction: PlatformStateTransaction, root: GatewayRoot): Promise<string | undefined> {
  if (root.desiredStatus !== "draining" || !root.gatewayId.startsWith("shared-")) return undefined;
  const scaler = await transaction.controllerState.sharedPoolScaler.get();
  const pairs = scaler?.replacements?.filter(pair => pair.sourceGatewayId === root.gatewayId);
  const target = pairs?.[0]?.targetGatewayId;
  return pairs?.length === 1 && target?.startsWith("shared-") && target !== root.gatewayId ? target : undefined;
}

export async function assertPairedSharedRecoveryRelease(
  transaction: PlatformStateTransaction,
  source: GatewayRoot,
  payload: ReleasePayload,
  now: number,
): Promise<void> {
  const targetId = await pairedDrainTarget(transaction, source);
  if (!targetId) return conflict("source recovery requires a paired Shared replacement");
  const [target, runtime] = await Promise.all([transaction.gateways.roots.get(targetId), transaction.fleetRegistry.get(targetId)]);
  if (!sharedPlacementReplacementReady(target, runtime, now) || !target?.liveRelease) {
    return conflict("source recovery requires a ready paired Shared replacement");
  }
  const liveRelease = await transaction.gateways.releases.get(targetId, target.liveRelease);
  if (!liveRelease || liveRelease.payloadHash !== releasePayloadHash(payload)) {
    conflict("source recovery release does not match the paired Shared replacement");
  }
}
async function assertNoSourceTransferTask(transaction: PlatformStateTransaction, gatewayId: string): Promise<void> {
  const tasks = await transaction.migrationTasks.listByStatus(["running"]);
  if (tasks.some(task => [task.sourceGatewayId, task.targetGatewayId].includes(gatewayId))) conflict("source recovery transfer task is active");
}
export async function readSharedSourceRecoveryAuthority(transaction: PlatformStateTransaction, gatewayId: string, ownOperationId?: string, predecessorId?: string): Promise<SharedSourceRecoveryAuthority> {
  const [root, roster, active] = await Promise.all([
    transaction.gateways.roots.get(gatewayId), transaction.gateways.assignments.list(gatewayId),
    transaction.journal.operations.listByStatus(["pending", "running"]),
  ]);
  if (!validRoot(root, gatewayId) || (!ownOperationId && root.runtimeRestartFence !== undefined)) return conflict("source recovery gateway authority is unavailable");
  const assignments = roster.map(assignmentIdentity).sort((a, b) => a.uid.localeCompare(b.uid));
  if (!assignments.length || new Set(assignments.map(row => row.slug)).size !== assignments.length) conflict("source recovery roster is unavailable");
  const byUid = new Map(assignments.map(row => [row.uid, row]));
  const sourceUids = new Set(byUid.keys());
  const fenced = [ownOperationId, predecessorId].some(owner => ownedSourceFence(root, owner, assignments));
  const competing = active.filter(operation => operation.id !== ownOperationId &&
    (operationTouchesSource(operation, gatewayId) || sourceUids.has(operation.input.uid as string)) &&
    !(fenced && pristineOutbound(operation, gatewayId, sourceUids)));
  const replacement = competing.length ? await pairedDrainTarget(transaction, root) : undefined;
  if (competing.some(operation => !recoverablePairedDrain(operation, byUid.get(operation.input.uid as string), gatewayId, replacement, sourceUids))) {
    conflict("another source operation is active");
  }
  const users = await transaction.users.records.getMany(assignments.map(row => row.uid));
  if (assignments.some(identity => !userMatches(users.get(identity.uid), identity, gatewayId))) conflict("source recovery user authority changed");
  await assertNoSourceTransferTask(transaction, gatewayId);
  const postgresAgentStores = await readPostgresSourceAgentStores(transaction, assignments);
  return { root: rootIdentity(root), assignments, postgresAgentStores, schedulerStateRecovery: true };
}
export function assertSharedSourceRecoveryUnchanged(current: SharedSourceRecoveryAuthority, captured: SharedSourceRecoveryAuthority): void {
  if (!isDeepStrictEqual(current, { root: captured.root, assignments: captured.assignments, postgresAgentStores: captured.postgresAgentStores, schedulerStateRecovery: captured.schedulerStateRecovery })) {
    conflict("source recovery custody changed");
  }
}

export interface SharedSourceRecoverySupersession {
  operationId: string; input: UntypedRecord; inputFingerprint: string; startedAt: number; completedAt: number; error: string; fence: UntypedRecord;
}
function failedPredecessorMatches(row: UntypedRecord, gatewayId: string): boolean {
  const input = row.input ?? {};
  return [row.kind === "restart-gateway", row.status === "failed", input.gatewayId === gatewayId,
    Number.isSafeInteger(row.startedAt), row.startedAt > 0,
    Number.isSafeInteger(row.completedAt), row.completedAt >= row.startedAt,
    row.cancellationRequestedAt === undefined, row.sourceRuntimeRecovery === undefined, row.sourceRecoverySupersededBy === undefined,
    input.sourceRecovery !== undefined, input.restoreRecovery === undefined].every(Boolean);
}
function startedDoctorMatches(row: UntypedRecord, fence: UntypedRecord): boolean {
  const doctor = fence.doctor ?? {}, proof = fence.installedImage ?? {}, target = fence.target ?? {}, gatewayImage = target.images?.gateway;
  return [doctor.error === undefined,
    Number.isSafeInteger(doctor.startedAt), doctor.startedAt > 0, typeof doctor.releaseKey === "string", Boolean(doctor.releaseKey),
    Number.isSafeInteger(fence.startedAt), fence.startedAt >= row.startedAt,
    Number.isSafeInteger(proof.verifiedAt), proof.verifiedAt >= fence.startedAt, proof.verifiedAt <= doctor.startedAt,
    doctor.startedAt <= row.completedAt, proof.podUid === target.podUid,
    typeof gatewayImage === "string" && /@sha256:[a-f0-9]{64}$/.test(gatewayImage),
    typeof proof.gatewayImageId === "string" && proof.gatewayImageId.endsWith(`@${String(gatewayImage).split("@")[1]}`)].every(Boolean);
}
function spentDoctorMatches(row: UntypedRecord, fence: UntypedRecord): boolean {
  const doctor = fence.doctor ?? {};
  return Object.keys(doctor).length === 3 && doctor.completedAt === undefined && doctor.verifiedAgentIds === undefined && startedDoctorMatches(row, fence);
}
function completedPostgresDoctorMatches(row: UntypedRecord, fence: UntypedRecord, source: SharedSourceRecoveryAuthority): boolean {
  const doctor = fence.doctor ?? {}, agentIds = source.postgresAgentStores?.map(store => store.agentId);
  return [Array.isArray(agentIds) && agentIds.length > 0, Object.keys(doctor).length === 5,
    Number.isSafeInteger(doctor.completedAt), doctor.completedAt >= doctor.startedAt, doctor.completedAt <= row.completedAt,
    typeof doctor.releaseKey === "string" && doctor.releaseKey.trim() === doctor.releaseKey && doctor.releaseKey.length <= 512,
    isDeepStrictEqual(doctor.verifiedAgentIds, agentIds), startedDoctorMatches(row, fence)].every(Boolean);
}
function predecessorDoctorMatches(row: UntypedRecord, fence: UntypedRecord, source: SharedSourceRecoveryAuthority): boolean {
  if (row.error === "another source operation is active") {
    return Object.keys(fence.doctor ?? {}).length === 1 && row.input?.sourceRecovery?.supersede === undefined;
  }
  return row.error === "source repair is not ready; outcome remains fenced" &&
    (spentDoctorMatches(row, fence) || completedPostgresDoctorMatches(row, fence, source));
}
function predecessorFenceMatches(request: { fence: UntypedRecord; operationId: string; source: SharedSourceRecoveryAuthority; input: UntypedRecord; row: UntypedRecord }): boolean {
  const { operationId, source } = request, fence = request.fence ?? {}, input = request.input ?? {}, doctor = fence.doctor ?? {}, target = fence.target ?? {};
  return [ownedSourceFence({ ...source.root, runtimeRestartFence: fence }, operationId, source.assignments), fence.phase === "dispatched",
    typeof target.podUid === "string", Boolean(target.podUid), typeof target.podName === "string", Boolean(target.podName),
    predecessorDoctorMatches(request.row, fence, source), doctor.requestId === operationId,
    target.sourceSha === input.sourceSha, isDeepStrictEqual(target.images, input.images),
    isDeepStrictEqual(target.postgresAgentStores, source.postgresAgentStores)].every(Boolean);
}
export function assertSharedSourceRecoveryPredecessor(request: {
  gatewayId: string; operationId: string; row: UntypedRecord; fence: UntypedRecord; source: SharedSourceRecoveryAuthority;
}): SharedSourceRecoverySupersession {
  const { gatewayId, operationId, row, fence, source } = request, input = row.input?.sourceRecovery;
  if (!failedPredecessorMatches(row, gatewayId) || !predecessorFenceMatches({ fence, operationId, source, input, row })) {
    conflict("source recovery predecessor is unavailable");
  }
  assertSharedSourceRecoveryUnchanged({ root: source.root, assignments: source.assignments, postgresAgentStores: source.postgresAgentStores, schedulerStateRecovery: source.schedulerStateRecovery }, input);
  const capturedInput = { ...row.input, sourceRecovery: { ...input } };
  delete capturedInput.sourceRecovery.supersede;
  return { operationId, input: capturedInput, inputFingerprint: operationAuditMutationFingerprint(row.input),
    startedAt: row.startedAt, completedAt: row.completedAt, error: row.error, fence };
}
export async function readSharedSourceRecoverySupersession(transaction: PlatformStateTransaction, gatewayId: string, operationId: string): Promise<{
  source: SharedSourceRecoveryAuthority; supersede: SharedSourceRecoverySupersession;
}> {
  const [root, prior, source] = await Promise.all([transaction.gateways.roots.get(gatewayId), transaction.journal.operations.get(operationId),
    readSharedSourceRecoveryAuthority(transaction, gatewayId, operationId)]);
  return { source, supersede: assertSharedSourceRecoveryPredecessor({ gatewayId, operationId,
    row: prior ?? {}, fence: root?.runtimeRestartFence ?? {}, source }) };
}

export { builderHasActiveEnvironmentRollout, builderHasDurableReleaseSelection, builderHasPreparedRebuildDestination } from "./environment-builder-rollout.js";
import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import { GATEWAY_UNREACHABLE_AFTER_MS, type NativeScheduleCheckpoint, type RuntimeConfigRestoreOmission, type ScheduleTransferDoc } from "@octogee/shared/types/fleet-controller";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { isOperationStallParked, isValidGatewayId, type OperationStallPark, type RetainedUserHome } from "@octogee/shared/types/glm";
import { parseAgentId, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { assertResumableParkedOperation, ParkedOperationResumeRefused, resumeParkedOperationInTransaction } from "./operation-stall-park.js";
import { requireClientPlacementOwner } from "./placement-automation-owner.js";
import { CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, readNativeSchedulerRetirementCustody } from "./placement-migrations.js";
import { markAssignmentStateInTransaction, resumedRestoreIntent } from "./fleet-state.js";
import { durableRebuildAllowsSourceHome, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk } from "./durable-rebuild-home.js";
export { durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableRebuildPreparationExpired, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import { readGatewayArtifactInStore } from "./gateway-live-release.js";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
import type {
  AgentStoreRecord, FleetRegistryRecord, GatewayAssignment, GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction, Stored, UserFenceName,
} from "./platform-state/index.js";

import { readSharedTranscriptStores, SharedStoreConflict, sharedReturnRepair, type VerifySharedStores } from "./shared-return-stores.js";
export { sharedTranscriptRoster, SharedStoreConflict, type VerifySharedStores } from "./shared-return-stores.js";

const CONFIG_COMMIT = /^[a-f0-9]{40}$/;
const SOURCE_SHA = /^[a-f0-9]{40}$/;
const PAYLOAD_HASH = /^[a-f0-9]{64}$/;
const DURABLE_REBUILD = "durable-rebuild";
const MIGRATE_USER = "migrate-user";

export class DurableRebuildApprovalChangedError extends Error {
  override name = "DurableRebuildApprovalChangedError";
}

export class SharedRetirementJournalMissingError extends Error {
  override name = "SharedRetirementJournalMissingError";
}

export interface DurableRebuildRequest {
  operationId: string;
  claimStartedAt: number;
  uid: string;
  slug: string;
  fromGatewayId: string;
  toGatewayId: string;
  expectedSourceEpoch: number;
  targetRelease: { release: number; openclawSourceSha: string; payloadHash: string };
  approvedConfigRevision: string;
  approvedWorkspaceCheckpoint: string;
  approvedScheduleCheckpoint: string;
  approvedConfigOmissions: RuntimeConfigRestoreOmission[];
  approvedHeldScheduleIds: string[];
  sourceInstanceId?: string;
  sourcePodUid?: string;
  wakeLease?: { leaseId: string; generation: number };
  targetInstanceId: string;
}

export interface DurableRebuildVm {
  name: string;
  zone: string;
  instanceId: string;
}

export type DurableRebuildWriter = DurableRebuildVm | { podUid: string };
export type DurableRebuildExcludedSource = DurableRebuildVm | { podUid: string; excludedAgentIds: string[] };

export const SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID = "octogee-unmatched-route";

export async function readSharedRebuildAgentIds(state: Pick<PlatformStateStore, "users">, uid: string, slug: string): Promise<string[]> {
  const [user, stores] = await Promise.all([state.users.records.get(uid), state.users.agentStores.list(uid)]);
  if (user?.slug !== slug) throw new Error("durable rebuild Shared agent owner changed");
  const ids = [...new Set([workspaceDefaultAgentId(slug), ...(user.openclaw.agentId ? [user.openclaw.agentId] : []),
    ...user.agents.agentIds, ...stores.flatMap(store => store.kind === "agent" && store.agentId !== SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID ? [store.agentId] : [])])].sort();
  if (ids.length > 512 || ids.some(id => {
    const agent = parseAgentId(id);
    return agent.kind === "unknown" || agent.username !== slug;
  })) throw new Error("durable rebuild Shared agent roster is incomplete or foreign");
  return ids;
}


export interface DurableRebuildWriters {
  source: DurableRebuildWriter;
  target: DurableRebuildVm;
}

function canonical(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(canonical);
  if (value && typeof value === "object") {
    return Object.fromEntries(Object.keys(value).sort().map(key =>
      [key, canonical((value as Record<string, unknown>)[key])]));
  }
  return value;
}

function checkpointHash(value: unknown): string {
  return createHash("sha256").update(JSON.stringify(canonical(value))).digest("hex");
}

export function durableWorkspaceApprovalHash(commits: Readonly<Record<string, string>>): string {
  return checkpointHash(commits);
}

export function durableScheduleApprovalHash(snapshot: NativeScheduleCheckpoint): string {
  function compare(left: string, right: string): number {
    if (left === right) return 0;
    return left < right ? -1 : 1;
  }
  return checkpointHash({
    version: snapshot.version,
    agentIds: [...snapshot.agentIds].sort(),
    jobs: [...snapshot.jobs].sort((a, b) => compare(a.id, b.id)),
    scratch: snapshot.scratch.map(({ updatedAtMs: _updatedAtMs, ...entry }) => entry).sort((a, b) => compare(a.jobId, b.jobId)),
    retainedJobIds: [...(snapshot.retainedJobIds ?? [])].sort(),
  });
}

export interface DurableRebuildDisks {
  sourceHomeDiskId?: string;
  sourceBootDiskId?: string;
  targetHomeDiskId: string;
  targetBootDiskId: string;
}

function readDisks(value: DurableRebuildDisks | undefined): DurableRebuildDisks | null {
  if (!value) return null;
  const { sourceHomeDiskId, sourceBootDiskId, targetHomeDiskId, targetBootDiskId } = value;
  const ids = sourceHomeDiskId === undefined && sourceBootDiskId === undefined
    ? [targetHomeDiskId, targetBootDiskId] : [sourceHomeDiskId, sourceBootDiskId, targetHomeDiskId, targetBootDiskId];
  return ids.every(id => typeof id === "string" && /^\d+$/.test(id)) && new Set(ids).size === ids.length ? value : null;
}

interface SavedRebuild extends DurableRebuildWriters {
  kind: typeof DURABLE_REBUILD;
  expectedSystemConfigCommit: string;
  workspaceCommits: Readonly<Record<string, string>>;
  savedAt: number;
  disks: DurableRebuildDisks;
}

export interface DurableRebuildRestore {
  targetEpoch: number;
  restorePending: boolean;
  expectedSystemConfigCommit: string;
  workspaceCommits: Readonly<Record<string, string>>;
  schedule: NativeScheduleCheckpoint;
  schedulerMigrationId?: string;
  schedulerActivated?: true;
}

export function normalizeDurableConfigOmissions(value: unknown): RuntimeConfigRestoreOmission[] | null {
  if (!Array.isArray(value) || value.some(entry => !entry || typeof entry.path !== "string" ||
      !entry.path || entry.path.length > 1_024 || entry.reason !== "target_rejected")) return null;
  const normalized = value.map(({ path, reason }) => ({ path, reason })).sort((left, right) => {
    if (left.path === right.path) return 0;
    return left.path < right.path ? -1 : 1;
  });
  return new Set(normalized.map(entry => entry.path)).size === normalized.length ? normalized : null;
}

export function readDurableRebuildRequest(op: Pick<OperationRecord, "id" | "startedAt" | "input">): DurableRebuildRequest {
  const { uid, userSlug: slug, fromGatewayId, toGatewayId, expectedSourceEpoch, targetRelease,
    sourceInstanceId, sourcePodUid, targetInstanceId } = op.input;
  const release = targetRelease as DurableRebuildRequest["targetRelease"] | undefined;
  const wakeLease = op.input.wakeLease as DurableRebuildRequest["wakeLease"];
  const approval = readRebuildApproval(op.input.approvedDurableInputs);
  const source = requestSource({ sourceInstanceId, sourcePodUid, targetInstanceId, wakeLease });
  if (op.input.durableRebuild !== true || typeof uid !== "string" || !uid || typeof slug !== "string" || !slug ||
      typeof fromGatewayId !== "string" || typeof toGatewayId !== "string" || fromGatewayId === toGatewayId ||
      typeof expectedSourceEpoch !== "number" || !validEpoch(expectedSourceEpoch) ||
      !validClaimStart(op.startedAt) || !source) throw invalidRequest();
  if (!validRelease(release) || !approval) throw invalidRequest();
  return { operationId: op.id, claimStartedAt: op.startedAt, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch,
    ...approval, ...source,
    targetRelease: { release: release.release, openclawSourceSha: release.openclawSourceSha, payloadHash: release.payloadHash } };
}

function readRebuildApproval(value: unknown) {
  const approval = value as Record<string, unknown> | undefined;
  const { configRevision: approvedConfigRevision, workspaceCheckpoint: approvedWorkspaceCheckpoint,
    scheduleCheckpoint: approvedScheduleCheckpoint } = approval ?? {};
  const approvedConfigOmissions = normalizeDurableConfigOmissions(approval?.configOmissions);
  const held = approval?.heldScheduleIds;
  const approvedHeldScheduleIds = Array.isArray(held) && held.every(id => typeof id === "string" && id.length > 0) &&
    new Set(held).size === held.length ? [...held].sort() : null;
  if (!approvedConfigOmissions || !approvedHeldScheduleIds ||
      !matchesHash(approvedConfigRevision, CONFIG_COMMIT) ||
      !matchesHash(approvedWorkspaceCheckpoint, PAYLOAD_HASH) ||
      !matchesHash(approvedScheduleCheckpoint, PAYLOAD_HASH)) return null;
  return { approvedConfigRevision, approvedWorkspaceCheckpoint, approvedScheduleCheckpoint, approvedConfigOmissions, approvedHeldScheduleIds };
}

function invalidRequest(): Error {
  return new Error("durable rebuild operation has no exact placement and release scope");
}
function validClaimStart(value: unknown): value is number {
  return typeof value === "number" && validPositiveInteger(value);
}
function validEpoch(value: number): boolean {
  return Number.isSafeInteger(value) && value >= 0;
}
function validPositiveInteger(value: number): boolean {
  return Number.isSafeInteger(value) && value > 0;
}
function matchesHash(value: unknown, pattern: RegExp): value is string {
  return typeof value === "string" && pattern.test(value);
}
function validRelease(value: DurableRebuildRequest["targetRelease"] | undefined): value is DurableRebuildRequest["targetRelease"] {
  return !!value && validPositiveInteger(value.release) && matchesHash(value.openclawSourceSha, SOURCE_SHA) && matchesHash(value.payloadHash, PAYLOAD_HASH);
}
function requestSource({ sourceInstanceId, sourcePodUid, targetInstanceId, wakeLease }: {
  sourceInstanceId: unknown; sourcePodUid: unknown; targetInstanceId: unknown; wakeLease: DurableRebuildRequest["wakeLease"];
}) {
  if (!matchesHash(targetInstanceId, /^\d+$/) || targetInstanceId === sourceInstanceId) return null;
  if (sourcePodUid === undefined && matchesHash(sourceInstanceId, /^\d+$/) && wakeLease === undefined) {
    return { sourceInstanceId, targetInstanceId };
  }
  if (sourceInstanceId !== undefined || !matchesHash(sourcePodUid, /^[a-z0-9-]{1,128}$/i)) return null;
  if (wakeLease === undefined) return { sourcePodUid, targetInstanceId };
  if (typeof wakeLease?.leaseId !== "string" || !wakeLease.leaseId || !validPositiveInteger(wakeLease.generation)) return null;
  return { sourcePodUid, targetInstanceId, wakeLease };
}

function scopedVm(runtime: FleetRegistryRecord | null): DurableRebuildVm | null {
  if (runtime?.runtime !== "gce-vm" || !runtime.vm?.instanceId) return null;
  return { name: runtime.vm.instanceName, zone: runtime.vm.zone, instanceId: runtime.vm.instanceId };
}

function ownsGateway(root: GatewayRoot | null, input: DurableRebuildRequest): root is GatewayRoot {
  return isolatedRebuildRootOwnsUser(root, input) && !root.runtimeRestartFence && !root.retirementClaim;
}

function isolatedRebuildRootOwnsUser(root: GatewayRoot | null, input: DurableRebuildRequest): root is GatewayRoot {
  return root?.ownerUid === input.uid && root.builderSlug === input.slug && root.gatewayClass === "isolated";
}

function savedRebuild(op: OperationRecord): SavedRebuild | null {
  const value = op.sourceRuntimeRecovery as Partial<SavedRebuild> | undefined;
  if (value?.kind !== DURABLE_REBUILD || !value.source || !value.target || !value.workspaceCommits ||
      !value.expectedSystemConfigCommit || !CONFIG_COMMIT.test(value.expectedSystemConfigCommit) ||
      !value.savedAt || !readDisks(value.disks)) return null;
  return value as SavedRebuild;
}

async function readRebuild(tx: PlatformStateTransaction, input: DurableRebuildRequest, status: "running" | "pending") {
  const { uid, operationId, fromGatewayId, toGatewayId, targetRelease } = input;
  const [op, user, source, target, sourceRuntime, targetRuntime, sourceAssignment, targetAssignments, targetArtifact, transfer] =
    await Promise.all([
      tx.journal.operations.get(operationId), tx.users.records.get(uid),
      tx.gateways.roots.get(fromGatewayId), tx.gateways.roots.get(toGatewayId),
      tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(toGatewayId),
      tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.list(toGatewayId),
      readGatewayArtifactInStore(tx, toGatewayId, targetRelease.release), tx.users.scheduleTransfers.get(uid, `mig-${operationId}`),
    ]);
  if (!op || !user || !source || !target || !targetRuntime) throw rebuildOwnershipChanged();
  if (![validOperationOwner(op, user, input, status), sourceRootMatches(source, input),
    targetReleaseMatches(target, targetRuntime, targetArtifact, input)].every(Boolean)) throw rebuildOwnershipChanged();
  const saved = savedRebuild(op);
  if (input.wakeLease && !saved && op.cutoverCommittedAt === undefined) await requireClientPlacementOwner(tx);
  const { sourceWriter, targetVm } = requireRebuildWriters(input, { sourceRuntime, targetRuntime, op, saved });
  const candidateHome = readDurableRebuildCandidateHome(targetRuntime);
  const sourceHome = readDurableRebuildHomeDisk(user.home.homeDisk);
  if (!candidateHome?.home || !candidateCustodyMatches(candidateHome, user, sourceHome, input, op)) {
    throw new Error("durable rebuild has no distinct candidate home custody");
  }
  if (candidateHome.phase === "preparing" && !durableRebuildAllowsSourceHome(user, fromGatewayId)) {
    throw new Error("durable rebuild source preparation custody changed");
  }
  return { op, user, source, target, sourceAssignment, targetAssignments, saved, transfer, sourceWriter, targetVm,
    targetRuntime, candidateHome, sourceHome };
}

function requireRebuildWriters(input: DurableRebuildRequest, { sourceRuntime, targetRuntime, op, saved }: {
  sourceRuntime: FleetRegistryRecord | null;
  targetRuntime: FleetRegistryRecord;
  op: OperationRecord;
  saved: SavedRebuild | null;
}) {
  const sourceWriter = readSourceWriter(sourceRuntime, input, op);
  const targetVm = scopedVm(targetRuntime);
  if (!sourceWriter || targetVm?.instanceId !== input.targetInstanceId || targetRuntime.vm?.status !== "RUNNING") {
    throw new Error("durable rebuild requires distinct owned virtual machines");
  }
  if (saved && !isDeepStrictEqual({ source: saved.source, target: saved.target }, { source: sourceWriter, target: targetVm })) {
    throw new Error("durable rebuild saved virtual machine identity changed");
  }
  return { sourceWriter, targetVm };
}

function rebuildOwnershipChanged(): Error {
  return new Error("durable rebuild ownership, operation claim, or target release changed");
}

type RebuildUser = NonNullable<Awaited<ReturnType<PlatformStateTransaction["users"]["records"]["get"]>>>;
type RebuildArtifact = Awaited<ReturnType<typeof readGatewayArtifactInStore>>;

function durableRebuildClaimStartedAt(op: OperationRecord, status: "running" | "pending") {
  return status === "running" ? op.startedAt : op.attemptHistory?.at(-1)?.startedAt ?? null;
}

function validOperationOwner(op: OperationRecord, user: RebuildUser, input: DurableRebuildRequest, status: "running" | "pending"): boolean {
  return [
    op.status === status, op.kind === MIGRATE_USER, op.origin === (input.wakeLease ? "automatic" : "operator"),
    op.input.source === "operator-durable-rebuild",
    isDeepStrictEqual(readDurableRebuildRequest({ ...op, startedAt: durableRebuildClaimStartedAt(op, status) }), input),
    user.slug === input.slug, user.openclaw.status === "complete", user.openclaw.managedBy !== "operator",
    accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }),
  ].every(Boolean);
}
function sourceRootMatches(source: GatewayRoot, input: DurableRebuildRequest): boolean {
  return !source.runtimeRestartFence && !source.retirementClaim &&
    (input.sourcePodUid ? source.gatewayClass === "shared" : ownsGateway(source, input));
}
function targetReleaseMatches(target: GatewayRoot, runtime: FleetRegistryRecord | null, artifact: RebuildArtifact,
  input: DurableRebuildRequest): runtime is FleetRegistryRecord {
  const { targetRelease } = input;
  return ownsGateway(target, input) && target.desiredStatus === "running" &&
    target.liveRelease === targetRelease.release && target.desiredRelease === targetRelease.release &&
    runtime?.release === targetRelease.release && ["provisioning", "serving"].includes(runtime.lifecycle) &&
    !!artifact && artifact.openclawSourceSha === targetRelease.openclawSourceSha && releasePayloadHash(artifact) === targetRelease.payloadHash;
}
function readSourceWriter(runtime: FleetRegistryRecord | null, input: DurableRebuildRequest, op: OperationRecord): DurableRebuildWriter | null {
  if (!input.sourcePodUid) {
    const vm = scopedVm(runtime);
    return vm?.instanceId === input.sourceInstanceId ? vm : null;
  }
  if (op.restoreAttempt?.phase === "dispatched" || op.cutoverCommittedAt !== undefined || sharedWriterCurrent(runtime, input.sourcePodUid)) {
    return { podUid: input.sourcePodUid };
  }
  return null;
}
function sharedWriterCurrent(runtime: FleetRegistryRecord | null, podUid: string): boolean {
  const observed = runtime?.kubernetes;
  return runtime?.runtime === "cluster" && observed?.totalPods === 1 && observed.readyPods === 1 &&
    observed.pods?.length === 1 && observed.pods[0].uid === podUid;
}
function candidateUsesFreshHome(target: RetainedUserHome | undefined, source: RetainedUserHome | null): boolean {
  return Boolean(target && source && target.id !== source.id && target.source !== source.source);
}
function candidateCustodyMatches(candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>, user: RebuildUser,
  sourceHome: ReturnType<typeof readDurableRebuildHomeDisk>, input: DurableRebuildRequest, op: OperationRecord): boolean {
  const distinctFromSource = input.sourcePodUid ? !sourceHome && !user.home.computer : candidateUsesFreshHome(candidate.home, sourceHome);
  const phaseMatches = candidate.phase === "preparing" ? distinctFromSource :
    op.restoreAttempt?.phase === "acknowledged" && candidate.home?.id === sourceHome?.id;
  return phaseMatches && candidate.uid === input.uid && candidate.instanceId === input.targetInstanceId &&
    candidate.sourceGatewayId === input.fromGatewayId && candidate.sourceAssignmentEpoch === input.expectedSourceEpoch &&
    isDeepStrictEqual(candidate.targetRelease, input.targetRelease);
}

type RebuildState = Awaited<ReturnType<typeof readRebuild>>;

function requireSourcePlacement(state: RebuildState, input: DurableRebuildRequest, allowCancelled = false) {
  const { op, user, sourceAssignment, targetAssignments, saved, source, targetRuntime } = state;
  const ownQuiesce = isOwnQuiesce(state, input);
  if (!sourceAssignment || ![
    user.gateway?.gatewayId === input.fromGatewayId, sourceAssignment.epoch === input.expectedSourceEpoch,
    sourceAssignment.slug === input.slug, targetAssignments.length === 0,
    saved ? ownQuiesce : sourceAssignment.state === "serving" || ownQuiesce,
    !user.fences.migration || ownQuiesce, targetRestoreHeld(targetRuntime, input.operationId),
    source.desiredStatus === (saved && !input.sourcePodUid ? "paused" : "running"),
    allowCancelled || saved || op.cancellationRequestedAt === undefined,
  ].every(Boolean) || hasForeignSourceFence(state, input)) {
    throw new Error("durable rebuild source placement changed");
  }
  if (!sourceLeaseMatches(user, input, op) || !targetLeaseMatches(state.target, user)) {
    throw new Error("durable rebuild source activation ownership changed");
  }
  return sourceAssignment;
}

function isOwnQuiesce(state: RebuildState, input: DurableRebuildRequest): boolean {
  return state.sourceAssignment?.state === "quiescing" && state.sourceAssignment.updatedByOperationId === input.operationId &&
    state.user.fences.migration?.operationId === input.operationId;
}
function targetRestoreHeld(runtime: FleetRegistryRecord, operationId: string): boolean {
  const process = runtime.heartbeat.openclawProcess;
  return (process?.state === "held" && process.migrationId === null) ||
    ((process?.state === "held" || process?.state === "hydrated") && process.migrationId === `mig-${operationId}`);
}
function hasForeignSourceFence(state: RebuildState, input: DurableRebuildRequest): boolean {
  return unsettledUserFences(state.user.fences).some(name => name !== "migration" &&
    (name !== "computerRecovery" || !state.saved || state.user.fences.computerRecovery?.operationId !== input.operationId));
}
function activeSourceLeaseMatches(lease: RebuildUser["activationLease"], fromGatewayId: string): boolean {
  return lease?.status === "active" && lease.targetGatewayId === fromGatewayId && lease.returnOperationId === undefined;
}

function sharedSourceLeaseMatches(lease: NonNullable<RebuildUser["activationLease"]>, toGatewayId: string | undefined): boolean {
  return lease.status === "parked" || lease.status === "requested" ||
    (lease.status === "provisioning" && toGatewayId !== undefined && lease.targetGatewayId === toGatewayId);
}

export function durableRebuildSourceLeaseMatches(input: {
  lease: RebuildUser["activationLease"];
  fromGatewayId: string;
  toGatewayId?: string;
  isSharedSource: boolean;
  wakeLease?: DurableRebuildRequest["wakeLease"];
  requireActiveLease?: boolean;
}): boolean {
  const { lease, fromGatewayId, toGatewayId, isSharedSource, wakeLease, requireActiveLease } = input;
  if (wakeLease) {
    return lease?.leaseId === wakeLease.leaseId && lease.generation === wakeLease.generation && lease.status === "requested";
  }
  if (requireActiveLease) return activeSourceLeaseMatches(lease, fromGatewayId);
  if (!lease) return true;
  if (isSharedSource) return sharedSourceLeaseMatches(lease, toGatewayId);
  return activeSourceLeaseMatches(lease, fromGatewayId) || lease.status === "parked" || lease.status === "failed";
}

function sourceLeaseMatches(user: RebuildUser, input: DurableRebuildRequest, op: Pick<OperationRecord, "input">): boolean {
  return durableRebuildSourceLeaseMatches({
    lease: user.activationLease,
    fromGatewayId: input.fromGatewayId,
    toGatewayId: input.toGatewayId,
    isSharedSource: input.sourcePodUid !== undefined,
    wakeLease: input.wakeLease,
    requireActiveLease: op.input.ownerRequested === true || op.input.environmentBuilderRollout === true,
  });
}

function targetLeaseMatches(target: GatewayRoot, user: RebuildUser): boolean {
  const lease = user.activationLease;
  return !lease || (target.allocation?.leaseId === lease.leaseId && target.allocation.generation === lease.generation);
}

export async function readDurableRebuildProgress(store: PlatformStateStore, input: DurableRebuildRequest, allowCancelled = false) {
  return store.transaction({ label: "durable-rebuild.read-progress", readOnly: true }, async tx => {
    const state = await readRebuild(tx, input, "running");
    if (state.op.restoreAttempt === undefined) requireSourcePlacement(state, input, allowCancelled);
    const { saved, sourceWriter, targetVm, op } = state;
    return { saved: saved !== null, reserved: op.restoreAttempt !== undefined, disks: saved?.disks,
      exclusion: op.restoreAttempt?.sharedSourceExclusion as { podUid: string; excludedAgentIds: string[] } | undefined, restorePending: op.restoreAttempt?.phase !== "acknowledged",
      writers: { source: sourceWriter, target: targetVm } };
  });
}

export async function setDurableRebuildSourceAdmission(
  store: PlatformStateStore,
  input: DurableRebuildRequest,
  writer: DurableRebuildWriter,
  gate: "quiescing" | "serving",
  now: number,
): Promise<void> {
  await store.transaction({ label: "durable-rebuild.source-admission" }, async tx => {
    const state = await readRebuild(tx, input, "running");
    const assignment = requireSourcePlacement(state, input, gate === "serving");
    if (state.saved || !isDeepStrictEqual(state.sourceWriter, writer) || state.op.cutoverCommittedAt !== undefined) {
      throw new Error("durable rebuild source admission no longer owns its virtual machine");
    }
    if (assignment.state === gate) return;
    await markAssignmentStateInTransaction(tx, {
      uid: input.uid, slug: input.slug, gatewayId: input.fromGatewayId, epoch: input.expectedSourceEpoch,
      state: gate, updatedByOperationId: input.operationId,
      expected: { state: assignment.state, updatedAt: assignment.updatedAt, updatedByOperationId: assignment.updatedByOperationId },
    }, now);
  });
}

export async function saveDurableRebuild(
  store: PlatformStateStore,
  input: DurableRebuildRequest,
  checkpoint: { writers: DurableRebuildWriters; disks: DurableRebuildDisks; flushStartedAt: number; systemConfigCommit: string; scheduleSnapshot: unknown },
  now: number,
): Promise<void> {
  await store.transaction({ label: "durable-rebuild.save" }, async tx => {
    const state = await readRebuild(tx, input, "running");
    const { source, user, sourceWriter, targetVm } = state;
    requireSourcePlacement(state, input);
    if (state.saved) return;
    const workspace = user.workspaceCheckpoint;
    const commits = parseWorkspaceCheckpoint(workspace?.commits);
    const schedule = parseScheduleCheckpoint(checkpoint.scheduleSnapshot);
    const migrationId = `mig-${input.operationId}`;
    const disks = readDisks(checkpoint.disks);
    if (!disks || !workspace || !commits || !schedule || !hasSaveReceipts(state, input, checkpoint, now,
      { disks, schedule, workspace })) {
      throw new Error("durable rebuild requires same-epoch Git, config and scheduler receipts");
    }
    if (checkpoint.systemConfigCommit !== input.approvedConfigRevision ||
        durableWorkspaceApprovalHash(commits) !== input.approvedWorkspaceCheckpoint ||
        durableScheduleApprovalHash(schedule) !== input.approvedScheduleCheckpoint) {
      throw new DurableRebuildApprovalChangedError("durable rebuild source data changed since preview");
    }
    const saved = {
      kind: DURABLE_REBUILD, expectedSystemConfigCommit: checkpoint.systemConfigCommit,
      workspaceCommits: commits, savedAt: now, source: sourceWriter, target: targetVm, disks,
    };
    await tx.users.scheduleTransfers.put(input.uid, {
      migrationId, slug: input.slug, sourceGatewayId: input.fromGatewayId, targetGatewayId: input.toGatewayId,
      nativeExport: { agentIds: schedule.agentIds, snapshot: schedule }, records: [], skipped: [], snapshotAt: now,
    });
    if ("instanceId" in sourceWriter) {
      await tx.users.records.setFence(input.uid, "computerRecovery", {
        operationId: input.operationId, gatewayId: input.fromGatewayId, instanceId: sourceWriter.instanceId,
        assignmentEpoch: input.expectedSourceEpoch,
      }, "absent");
      await tx.gateways.roots.patch(input.fromGatewayId, { desiredStatus: "paused", updatedBy: input.operationId, updatedAt: now },
        { revision: source.revision });
    }
    await tx.journal.operations.patch(input.operationId, { sourceRuntimeRecovery: saved, lastProgressAt: now },
      { status: ["running"], startedAt: input.claimStartedAt });
  });
}

function hasSaveReceipts(state: RebuildState, input: DurableRebuildRequest, checkpoint: { writers: DurableRebuildWriters; flushStartedAt: number },
  now: number, verified: { disks: DurableRebuildDisks; schedule: NativeScheduleCheckpoint; workspace: NonNullable<RebuildUser["workspaceCheckpoint"]> },
): boolean {
  const { disks, schedule, workspace } = verified;
  return [
    disks.sourceHomeDiskId === state.sourceHome?.id, disks.targetHomeDiskId === state.candidateHome.home?.id,
    isDeepStrictEqual(checkpoint.writers, { source: state.sourceWriter, target: state.targetVm }),
    state.sourceAssignment?.state === "quiescing", workspace.gatewayId === input.fromGatewayId,
    workspace.assignmentEpoch === input.expectedSourceEpoch, workspace.observedAt >= checkpoint.flushStartedAt,
    workspace.observedAt <= now + 5_000, schedule.operationId === `mig-${input.operationId}`,
    schedule.agentIds.every(id => {
      const agent = parseAgentId(id);
      return agent.kind !== "unknown" && agent.username === input.slug;
    }),
    schedule.jobs.every(job => schedule.agentIds.includes(job.agentId)),
  ].every(Boolean);
}

function rebuildReservedSourceMatches(source: RebuildState["sourceAssignment"], input: DurableRebuildRequest, committed: boolean): boolean {
  if (committed) return source === null;
  return source?.state === "quiescing" && source.slug === input.slug && source.epoch === input.expectedSourceEpoch &&
    source.updatedByOperationId === input.operationId;
}

function savedExclusionMatches(state: RebuildState, input: DurableRebuildRequest, excluded: DurableRebuildExcludedSource,
  schedule: NativeScheduleCheckpoint): boolean {
  const sourceIdentity = "podUid" in excluded ? { podUid: excluded.podUid } : excluded;
  return [
    isDeepStrictEqual(state.saved?.source, sourceIdentity),
    !("instanceId" in excluded) || (state.source.desiredStatus === "paused" && state.source.updatedBy === input.operationId),
    schedule.operationId === `mig-${input.operationId}`, state.transfer?.targetGatewayId === input.toGatewayId,
    state.transfer?.sourceGatewayId === input.fromGatewayId,
  ].every(Boolean);
}
function resumeReservedRebuild(state: RebuildState, input: DurableRebuildRequest, excluded: DurableRebuildExcludedSource, targetEpoch: number): boolean {
  const { op, sourceAssignment, targetAssignments, user } = state;
  const intent = op.restoreAttempt;
  const [assignment] = targetAssignments;
  const committed = op.cutoverCommittedAt !== undefined;
  if (!intent || !assignment || ![
    user.gateway?.gatewayId === (committed ? input.toGatewayId : input.fromGatewayId),
    rebuildReservedSourceMatches(sourceAssignment, input, committed), targetAssignments.length === 1,
    assignment.state === (committed ? "serving" : "migrating"), assignment.uid === input.uid,
    assignment.epoch === targetEpoch, assignment.updatedByOperationId === input.operationId,
    intent.freshRuntimeStores === true, isDeepStrictEqual(intent.targetRelease, input.targetRelease),
    !("podUid" in excluded) || isDeepStrictEqual(intent.sharedSourceExclusion, excluded),
    intent.phase === (committed ? "acknowledged" : "dispatched"),
  ].every(Boolean)) throw new Error("durable rebuild restore ownership changed");
  return !committed;
}

async function assertExcludedRebuildSource(tx: PlatformStateTransaction, user: RebuildUser, input: DurableRebuildRequest,
  excludedSource: DurableRebuildExcludedSource): Promise<void> {
  const { uid, slug, fromGatewayId } = input;
  const fence = user.fences.computerRecovery;
  if ("instanceId" in excludedSource && (!fence || fence.instanceId !== excludedSource.instanceId || fence.gatewayId !== fromGatewayId ||
      fence.assignmentEpoch !== input.expectedSourceEpoch)) throw new Error("durable rebuild source exclusion fence changed");
  if ("podUid" in excludedSource && !isDeepStrictEqual(excludedSource.excludedAgentIds, await readSharedRebuildAgentIds(tx, uid, slug))) {
    throw new Error("durable rebuild Shared source unmount did not cover its exact agent roster");
  }
}

export async function assertPlannedRebuildReclaim(tx: PlatformStateTransaction, op: Stored<OperationRecord>): Promise<void> {
  const input = readDurableRebuildRequest({ ...op, startedAt: durableRebuildClaimStartedAt(op, "pending") });
  const state = await readRebuild(tx, input, "pending");
  const { user, sourceWriter, transfer } = state;
  const fence = user.fences.computerRecovery;
  const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
  if (!fence || !schedule || !("instanceId" in sourceWriter) ||
      fence.operationId !== op.id || fence.gatewayId !== input.fromGatewayId || fence.instanceId !== input.sourceInstanceId ||
      fence.assignmentEpoch !== input.expectedSourceEpoch || !savedExclusionMatches(state, input, sourceWriter, schedule)) {
    throw new Error("durable rebuild does not own its original computer recovery fence");
  }
  if (!state.op.restoreAttempt) {
    requireSourcePlacement(state, input);
    return;
  }
  const assignmentEpoch = input.expectedSourceEpoch + 1;
  const { uid, slug, fromGatewayId, toGatewayId: gatewayId, operationId, claimStartedAt } = input;
  if (!resumeReservedRebuild(state, input, sourceWriter, assignmentEpoch) || !isOwnQuiesce(state, input) ||
      unsettledUserFences(user.fences).some(name => !["migration", "restoreFence", "computerRecovery"].includes(name))) {
    throw new Error("durable rebuild no longer owns its pending restore");
  }
  resumedRestoreIntent({ user, operation: { ...state.op } }, {
    uid, slug, gatewayId, fromGatewayId, assignmentEpoch, operationId, claimStartedAt,
  });
}

export async function reserveDurableRebuild(
  store: PlatformStateStore,
  input: DurableRebuildRequest,
  excludedSource: DurableRebuildExcludedSource,
  now: number,
): Promise<DurableRebuildRestore> {
  return store.transaction({ label: "durable-rebuild.reserve" }, async tx => {
    const state = await readRebuild(tx, input, "running");
    const { op, saved, transfer, user, candidateHome, sourceHome } = state;
    const targetEpoch = input.expectedSourceEpoch + 1;
    const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
    if (!saved || !schedule || !savedExclusionMatches(state, input, excludedSource, schedule)) {
      throw new Error("durable rebuild has no saved and excluded source");
    }
    const restore = { targetEpoch, expectedSystemConfigCommit: saved.expectedSystemConfigCommit, workspaceCommits: saved.workspaceCommits, schedule };
    const sourceRuntimeRecovery = withTargetRebuildScheduler(op);
    const schedulerMigrationId = sourceRuntimeRecovery.targetSchedulerMigrationId;
    const claim = { status: ["running"] as const, startedAt: input.claimStartedAt };
    if (op.restoreAttempt) {
      const restorePending = resumeReservedRebuild(state, input, excludedSource, targetEpoch);
      return resumeTargetRebuildScheduler(tx, op, claim, { ...restore, restorePending }, sourceRuntimeRecovery);
    }
    requireSourcePlacement(state, input);
    const { uid, slug, toGatewayId, fromGatewayId, operationId, claimStartedAt } = input;
    await assertExcludedRebuildSource(tx, user, input, excludedSource);
    const handoff = { uid, slug, migrationId: `mig-${op.id}`, fromGatewayId, toGatewayId, stageAfterCutover: true as const };
    const lease = user.activationLease;
    const dispatch = {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: targetEpoch, operationId, claimStartedAt,
      attemptId: `${operationId}-${claimStartedAt}`, dispatchClaimStartedAt: claimStartedAt, phase: "dispatched",
      dispatchedAt: now, targetRelease: input.targetRelease, expectedSystemConfigCommit: saved.expectedSystemConfigCommit,
      workspaceCommits: saved.workspaceCommits, freshRuntimeStores: true,
      rebuildActivationScope: lease ? { leaseId: lease.leaseId, generation: lease.generation, status: lease.status,
        targetGatewayId: lease.targetGatewayId ?? null } : null,
      ...("podUid" in excludedSource ? { sharedSourceExclusion: excludedSource } : {}),
      durableRebuildHomePromotion: { sourceHome, targetHome: candidateHome.home,
        ...(input.sourceInstanceId ? { sourceInstanceId: input.sourceInstanceId } : { sourcePodUid: input.sourcePodUid }),
        targetInstanceId: input.targetInstanceId },
    };
    await tx.gateways.assignments.put({
      gatewayId: toGatewayId, uid, slug, state: "migrating", source: MIGRATE_USER,
      epoch: targetEpoch, createdAt: now, updatedAt: now, updatedByOperationId: operationId,
    });
    await tx.users.records.setFence(uid, "restoreFence", dispatch, "absent");
    await tx.journal.operations.patch(operationId, {
      restoreAttempt: dispatch, schedulerHandoff: handoff, sourceRuntimeRecovery, lastProgressAt: now,
    }, claim);
    return { ...restore, restorePending: true, schedulerMigrationId };
  });
}

function withTargetRebuildScheduler(op: Stored<OperationRecord>) {
  const targetSchedulerMigrationId = `mig-${op.id}-declarations`;
  const recorded = op.sourceRuntimeRecovery?.targetSchedulerMigrationId;
  if (recorded !== undefined && recorded !== targetSchedulerMigrationId) {
    throw new Error("durable rebuild target scheduler identity changed");
  }
  return { ...op.sourceRuntimeRecovery, targetSchedulerMigrationId };
}

async function resumeTargetRebuildScheduler(
  tx: PlatformStateTransaction, op: Stored<OperationRecord>, claim: { revision?: Stored<OperationRecord>["revision"]; status: readonly ["running"]; startedAt: number },
  restore: DurableRebuildRestore, sourceRuntimeRecovery: ReturnType<typeof withTargetRebuildScheduler>,
): Promise<DurableRebuildRestore> {
  if (op.sourceRuntimeRecovery?.targetSchedulerMigrationId === undefined) {
    if (!restore.restorePending) return restore;
    await tx.journal.operations.patch(op.id, { sourceRuntimeRecovery }, claim);
  }
  return { ...restore, schedulerMigrationId: sourceRuntimeRecovery.targetSchedulerMigrationId,
    ...(Number.isSafeInteger(op.sourceRuntimeRecovery?.targetSchedulerActivatedAt) ? { schedulerActivated: true } : {}) };
}

export async function recordDurableRebuildTargetProgress(store: PlatformStateStore, input: DurableRebuildRequest,
  phase: "scheduler-activated" | "serving", now: number): Promise<void> {
  await store.transaction({ label: "durable-rebuild.target-progress" }, async tx => {
    const state = await readRebuild(tx, input, "running");
    const { op, sourceWriter } = state;
    const recovery = withTargetRebuildScheduler(op);
    const exclusion = "instanceId" in sourceWriter ? sourceWriter : op.restoreAttempt?.sharedSourceExclusion as DurableRebuildExcludedSource | undefined;
    if (!exclusion || op.sourceRuntimeRecovery?.targetSchedulerMigrationId !== recovery.targetSchedulerMigrationId ||
        resumeReservedRebuild(state, input, exclusion, input.expectedSourceEpoch + 1)) {
      throw new Error("durable rebuild target progress lost its acknowledged placement");
    }
    const schedulerActivatedAt = op.sourceRuntimeRecovery?.targetSchedulerActivatedAt;
    if (phase === "scheduler-activated") {
      if (Number.isSafeInteger(schedulerActivatedAt)) return;
    } else {
      if (!Number.isSafeInteger(schedulerActivatedAt)) throw new Error("durable rebuild target scheduler is not activated");
      if (Number.isSafeInteger(op.sourceRuntimeRecovery?.targetServingAt)) return;
      await recordActiveTargetAvailability(tx, state.user, input, now);
    }
    const milestone = phase === "scheduler-activated" ? { targetSchedulerActivatedAt: now } : { targetServingAt: now };
    await tx.journal.operations.patch(op.id, { sourceRuntimeRecovery: { ...recovery, ...milestone }, lastProgressAt: now },
      { status: ["running"], startedAt: input.claimStartedAt });
  });
}

async function recordActiveTargetAvailability(tx: PlatformStateTransaction, user: RebuildUser, input: DurableRebuildRequest, now: number) {
  const lease = user.activationLease;
  if (lease?.status !== "active" || lease.targetGatewayId !== input.toGatewayId) return;
  await tx.users.records.patchActivationLease(input.uid, { recoveryReadyAt: now },
    { leaseId: lease.leaseId, generation: lease.generation, status: ["active"] });
}

type SharedRebuildRelease = DurableRebuildRequest["targetRelease"];

type SharedWriterSelection = { uid: unknown; name: unknown; release: SharedRebuildRelease; requireReady?: boolean };

function automaticSharedRootMatches(root: GatewayRoot, release: SharedRebuildRelease, role: "source" | "target") {
  const active = root.desiredStatus === "running" || (role === "source" && root.desiredStatus === "draining");
  return [root.gatewayClass === "shared", !root.ownerUid, !root.builderSlug, !root.retirementClaim, !root.runtimeRestartFence,
    active, root.liveRelease === release.release, role === "source" || root.desiredRelease === release.release].every(Boolean);
}

function automaticSharedRegistryMatches(runtime: FleetRegistryRecord, selection: SharedWriterSelection, now: number) {
  const observed = runtime.kubernetes;
  const [pod] = observed?.pods ?? [];
  return observed && [
    runtime.runtime === "cluster", runtime.release === selection.release.release,
    runtime.openclawHealthyBuild === selection.release.openclawSourceSha,
    selection.requireReady === false || (observed.status === "ready" && observed.readyPods === 1),
    observed.totalPods === 1,
    observed.observedAt <= now, observed.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
    observed.pods?.length === 1, typeof selection.uid === "string", typeof selection.name === "string",
    pod?.uid === selection.uid, pod?.name === selection.name,
  ].every(Boolean);
}

async function automaticSharedWriterMatches(tx: PlatformStateTransaction, gatewayId: string,
  selection: SharedWriterSelection, role: "source" | "target", now: number,
): Promise<boolean> {
  const { uid, name, release } = selection;
  const [root, runtime, artifact] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId), readGatewayArtifactInStore(tx, gatewayId, release.release),
  ]);
  const writer = root?.ephemeralWriter;
  return Boolean(root && runtime && artifact && [
    automaticSharedRootMatches(root, release, role), automaticSharedRegistryMatches(runtime, selection, now),
    !writer || (!writer.exclusion && writer.podUid === uid && writer.podName === name),
    artifact.openclawSourceSha === release.openclawSourceSha, /@sha256:[a-f0-9]{64}$/.test(artifact.imageTag),
    releasePayloadHash(artifact) === release.payloadHash,
  ].every(Boolean));
}

type AutomaticSharedClaim = { operationId: string; claimStartedAt: number };

async function readAutomaticSharedClaim(tx: PlatformStateTransaction, { operationId, claimStartedAt }: AutomaticSharedClaim) {
  const op = await tx.journal.operations.get(operationId);
  const input = op?.input;
  if (!op || !input || ![
    op.kind === MIGRATE_USER, op.origin === "automatic", op.status === "running", op.startedAt === claimStartedAt,
    input.durableRebuild === true, input.source === CONTINUOUS_PLACEMENT_SOURCE,
  ].every(Boolean)) throw new Error("automatic Shared rebuild claim changed");
  return readAutomaticSharedSelection(op);
}

function readAutomaticSharedSelection(op: Stored<OperationRecord>) {
  const { input } = op;
  const { uid, slug, fromGatewayId, toGatewayId } = automaticSharedIdentity(input);
  const { expectedSourceEpoch } = input;
  const sourceRelease = input.sourceRelease as SharedRebuildRelease | undefined;
  const targetRelease = input.targetRelease as SharedRebuildRelease | undefined;
  const target = input.plannedSharedRestore as { targetPodUid?: string; targetPodName?: string } | undefined;
  if (typeof expectedSourceEpoch !== "number" || !validEpoch(expectedSourceEpoch) ||
      !validRelease(sourceRelease) || !validRelease(targetRelease) || sourceRelease.payloadHash === targetRelease.payloadHash) {
    throw new Error("automatic Shared rebuild immutable selection changed");
  }
  const sourcePod = { uid: input.sourcePodUid, name: input.sourcePodName };
  const targetPod = { uid: target?.targetPodUid, name: target?.targetPodName };
  return { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod };
}

function automaticSharedIdentity(input: OperationRecord["input"]) {
  const { uid, userSlug: slug, fromGatewayId, toGatewayId } = input;
  if (typeof uid !== "string" || typeof slug !== "string" || typeof fromGatewayId !== "string" ||
      typeof toGatewayId !== "string" || fromGatewayId === toGatewayId) {
    throw new Error("automatic Shared rebuild placement identity changed");
  }
  return { uid, slug, fromGatewayId, toGatewayId };
}

type AutomaticSharedScope = Awaited<ReturnType<typeof readAutomaticSharedClaim>>;

function automaticSharedUserMatches(user: RebuildUser, slug: string, gatewayId: string): boolean {
  return [user.slug === slug, user.gateway?.gatewayId === gatewayId, user.openclaw.status === "complete",
    user.openclaw.managedBy !== "operator", accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined })].every(Boolean);
}

function hasOnlyAutomaticSharedSourceFences(user: RebuildUser, allowed: readonly UserFenceName[] = []): boolean {
  const { pendingNativeSchedulerRetirement: _retirement, ...fences } = user.fences;
  return !unsettledUserFences(fences).some(name => !allowed.includes(name));
}

async function ownsAutomaticSharedSource(tx: PlatformStateTransaction, user: RebuildUser | null, scope: AutomaticSharedScope): Promise<boolean> {
  return user !== null && automaticSharedUserMatches(user, scope.slug, scope.fromGatewayId) &&
    user.fences.migration?.operationId === scope.op.id && hasOnlyAutomaticSharedSourceFences(user, ["migration"]) &&
    await readNativeSchedulerRetirementCustody(tx, user) === "confirmed";
}

function holdsAutomaticSharedSource(source: GatewayAssignment | undefined | null, scope: AutomaticSharedScope): source is GatewayAssignment {
  return Boolean(source && [source.gatewayId === scope.fromGatewayId, source.slug === scope.slug, source.epoch === scope.expectedSourceEpoch,
    source.state === "quiescing", source.updatedByOperationId === scope.op.id].every(Boolean));
}


export async function saveAutomaticSharedRebuild(
  store: PlatformStateStore, claim: AutomaticSharedClaim,
  checkpoint: AutomaticSharedCheckpoint, now = Date.now(),
) {
  const { operationId, claimStartedAt } = claim;
  return store.transaction({ label: "automatic-shared-rebuild.save" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = scope;
    if (op.cutoverCommittedAt !== undefined || op.sourceRuntimeRecovery?.sharedSourceRollback !== undefined) {
      throw new Error("automatic Shared rebuild source checkpoint already committed or recovering");
    }
    const [user, assignments, sourceMatches, targetMatches, transfer] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
      automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now),
      tx.users.scheduleTransfers.get(uid, `mig-${operationId}`),
    ]);
    const [source] = assignments;
    if (!user || ![sourceMatches, targetMatches, assignments.length === 1].every(Boolean) || !await ownsAutomaticSharedSource(tx, user, scope) ||
        !holdsAutomaticSharedSource(source, scope)) {
      throw new Error("automatic Shared rebuild source or destination custody changed");
    }
    const prior = priorAutomaticSharedCheckpoint(scope, transfer);
    if (prior) return prior;
    const [roster, projects] = await Promise.all([readSharedRebuildAgentIds(tx, uid, slug), tx.workspaces.projects.list(slug)]);
    const archivedAgentIds = new Set(projects
      .filter(project => project.ownerUid === uid && (project.status === "archived" || project.commercialLifecycleStatus === "archived"))
      .map(project => projectAgentId(slug, project.projectSlug)));
    const { commits, schedule } = parseAutomaticSharedSourceCheckpoint(scope, user, source, { checkpoint, roster, archivedAgentIds }, now);
    const saved = { kind: DURABLE_REBUILD, sourceEpoch: expectedSourceEpoch, expectedSystemConfigCommit: checkpoint.systemConfigCommit,
      workspaceCommits: commits, flushStartedAt: checkpoint.flushStartedAt, savedAt: now };
    await tx.users.scheduleTransfers.put(uid, { migrationId: schedule.operationId, slug, sourceGatewayId: fromGatewayId, targetGatewayId: toGatewayId,
      nativeExport: { agentIds: schedule.agentIds, snapshot: schedule }, records: [], skipped: [], snapshotAt: now });
    await tx.journal.operations.patch(operationId, { sourceRuntimeRecovery: saved, lastProgressAt: now },
      { revision: op.revision, status: ["running"], startedAt: claimStartedAt });
    return saved;
  });
}

function priorAutomaticSharedCheckpoint(scope: AutomaticSharedScope, transfer: ScheduleTransferDoc | null) {
  const { op, expectedSourceEpoch, fromGatewayId, toGatewayId } = scope;
  const saved = op.sourceRuntimeRecovery;
  if (saved && transfer && [saved.kind === DURABLE_REBUILD, saved.sourceEpoch === expectedSourceEpoch, transfer.snapshotAt === saved.savedAt,
    transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === toGatewayId].every(Boolean)) return saved;
  if (saved !== undefined || transfer !== null || op.cancellationRequestedAt !== undefined) {
    throw new Error("automatic Shared rebuild source checkpoint already claimed");
  }
  return null;
}

function sharedSchedulerMatchesRoster(schedule: NativeScheduleCheckpoint, roster: readonly string[], archivedAgentIds: ReadonlySet<string>): boolean {
  const scheduled = new Set(schedule.agentIds);
  const expected = roster.filter(agentId => scheduled.has(agentId) || !archivedAgentIds.has(agentId));
  return isDeepStrictEqual([...schedule.agentIds].sort(), expected) && schedule.jobs.every(job => scheduled.has(job.agentId));
}

function parseAutomaticSharedSourceCheckpoint(scope: AutomaticSharedScope, user: RebuildUser, source: GatewayAssignment,
  { checkpoint, roster, archivedAgentIds }: { checkpoint: AutomaticSharedCheckpoint; roster: string[]; archivedAgentIds: ReadonlySet<string> }, now: number,
) {
  const { fromGatewayId, expectedSourceEpoch } = scope;
  const { id: operationId } = scope.op;
  const workspace = user.workspaceCheckpoint;
  const commits = parseWorkspaceCheckpoint(workspace?.commits);
  const schedule = parseScheduleCheckpoint(checkpoint.scheduleSnapshot);
  if (!commits || !workspace || !schedule || ![
    workspace.gatewayId === fromGatewayId, workspace.assignmentEpoch === expectedSourceEpoch,
    validClaimStart(checkpoint.flushStartedAt), checkpoint.flushStartedAt >= source.updatedAt,
    workspace.observedAt >= checkpoint.flushStartedAt, workspace.observedAt <= now,
    matchesHash(checkpoint.systemConfigCommit, CONFIG_COMMIT), schedule.operationId === `mig-${operationId}`,
    sharedSchedulerMatchesRoster(schedule, roster, archivedAgentIds),
  ].every(Boolean)) {
    throw new Error("automatic Shared rebuild requires same-epoch Git, config and tenant scheduler receipts");
  }
  return { commits, schedule };
}

type AutomaticSharedCheckpoint = { flushStartedAt: number; systemConfigCommit: string; scheduleSnapshot: unknown };

export async function reserveAutomaticSharedRebuild(
  store: PlatformStateStore, claim: AutomaticSharedClaim,
  exclusion: { podUid: string; excludedAgentIds: string[] }, now = Date.now(),
): Promise<DurableRebuildRestore> {
  const { operationId, claimStartedAt } = claim;
  return store.transaction({ label: "automatic-shared-rebuild.reserve" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, targetRelease, sourcePod, targetPod } = scope;
    const targetEpoch = expectedSourceEpoch + 1;
    const migrationId = `mig-${operationId}`;
    const [user, source, target, transfer, targetMatches] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.get(toGatewayId, uid),
      tx.users.scheduleTransfers.get(uid, migrationId), automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now),
    ]);
    const saved = op.sourceRuntimeRecovery;
    const restore = readStoredAutomaticSharedRestore(scope, transfer);
    const { expectedSystemConfigCommit, workspaceCommits } = restore;
    const committed = op.cutoverCommittedAt !== undefined;
    const intent = op.restoreAttempt;
    const sourceIsQuiescing = holdsAutomaticSharedSource(source, scope);
    if (!user || ![targetMatches, user.slug === slug, user.gateway?.gatewayId === (committed ? toGatewayId : fromGatewayId),
      committed ? source === null : sourceIsQuiescing].every(Boolean)) {
      throw new Error("automatic Shared rebuild destination reservation changed");
    }
    const sourceRuntimeRecovery = withTargetRebuildScheduler(op);
    const schedulerMigrationId = sourceRuntimeRecovery.targetSchedulerMigrationId;
    const claimGuard = { revision: op.revision, status: ["running"] as const, startedAt: claimStartedAt };
    if (intent) {
      if (!committed) await assertAutomaticSharedDispatchSourceFences(tx, user, op.id);
      assertExistingAutomaticSharedDispatch(scope, { target, intent, user, committed, exclusion });
      return resumeTargetRebuildScheduler(tx, op, claimGuard, { ...restore, restorePending: !committed }, sourceRuntimeRecovery);
    }
    const excluded = saved?.sharedSourceExclusionConfirmed;
    const [roster, assignments] = await Promise.all([
      readSharedRebuildAgentIds(tx, uid, slug), tx.gateways.assignments.listForUid(uid),
    ]);
    if (![sourcePod.uid === exclusion.podUid, isDeepStrictEqual(exclusion.excludedAgentIds, roster),
      isDeepStrictEqual(excluded, exclusion), !committed, !target, assignments.length === 1, await ownsAutomaticSharedSource(tx, user, scope),
    ].every(Boolean)) {
      throw new Error("automatic Shared rebuild source exclusion changed");
    }
    const lease = user.activationLease;
    const dispatch = {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: targetEpoch, operationId, claimStartedAt,
      attemptId: `${operationId}-${claimStartedAt}`, dispatchClaimStartedAt: claimStartedAt, phase: "dispatched",
      dispatchedAt: now, targetRelease, expectedSystemConfigCommit, workspaceCommits, freshRuntimeStores: true,
      plannedSharedRestore: op.input.plannedSharedRestore, sharedSourceExclusion: exclusion,
      rebuildActivationScope: lease ? { leaseId: lease.leaseId, generation: lease.generation, status: lease.status,
        targetGatewayId: lease.targetGatewayId ?? null } : null,
    };
    await tx.gateways.assignments.put({ gatewayId: toGatewayId, uid, slug, state: "migrating", source: MIGRATE_USER,
      epoch: targetEpoch, createdAt: now, updatedAt: now, updatedByOperationId: operationId });
    await tx.users.records.setFence(uid, "restoreFence", dispatch, "absent");
    await tx.journal.operations.patch(operationId, {
      restoreAttempt: dispatch, schedulerHandoff: { uid, slug, migrationId, fromGatewayId, toGatewayId, stageAfterCutover: true },
      sourceRuntimeRecovery, lastProgressAt: now,
    }, claimGuard);
    return { ...restore, restorePending: true, schedulerMigrationId };
  });
}

async function assertAutomaticSharedDispatchSourceFences(tx: PlatformStateTransaction, user: RebuildUser, operationId: string): Promise<void> {
  if (user.fences.migration?.operationId !== operationId ||
      !hasOnlyAutomaticSharedSourceFences(user, ["migration", "restoreFence"]) ||
      await readNativeSchedulerRetirementCustody(tx, user) !== "confirmed") {
    throw new Error("automatic Shared rebuild restore fence or native retirement authority changed");
  }
}

function assertExistingAutomaticSharedDispatch(scope: AutomaticSharedScope, {
  target, intent, user, committed, exclusion,
}: { target: GatewayAssignment | null; intent: Readonly<Record<string, unknown>>; user: RebuildUser; committed: boolean; exclusion: unknown }) {
  if (!target || ![
    target.epoch === scope.expectedSourceEpoch + 1, target.updatedByOperationId === scope.op.id,
    target.state === (committed ? "serving" : "migrating"), intent.phase === (committed ? "acknowledged" : "dispatched"),
    intent.freshRuntimeStores === true, isDeepStrictEqual(intent.targetRelease, scope.targetRelease),
    isDeepStrictEqual(intent.sharedSourceExclusion, exclusion), committed || currentSharedDispatch(user.fences.restoreFence, intent),
  ].every(Boolean)) throw new Error("automatic Shared rebuild lost the original restore dispatch");
}

function readStoredAutomaticSharedRestore(scope: AutomaticSharedScope, transfer: ScheduleTransferDoc | null) {
  const { op, expectedSourceEpoch, slug, fromGatewayId, toGatewayId, targetPod } = scope;
  const migrationId = `mig-${op.id}`;
  const targetEpoch = expectedSourceEpoch + 1;
  const saved = op.sourceRuntimeRecovery;
  const workspaceCommits = parseWorkspaceCheckpoint(saved?.workspaceCommits);
  const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
  const expectedSystemConfigCommit = saved?.expectedSystemConfigCommit;
  const preflight = saved?.targetPreflight as { configRevision?: unknown; targetPodUid?: unknown; skippedSettings?: unknown } | undefined;
  if (!saved || !workspaceCommits || !matchesHash(expectedSystemConfigCommit, CONFIG_COMMIT) || !schedule || !transfer || !preflight ||
      ![
        saved.kind === DURABLE_REBUILD, saved.sourceEpoch === expectedSourceEpoch, schedule.operationId === migrationId,
        transfer.snapshotAt === saved.savedAt, transfer.slug === slug, transfer.sourceGatewayId === fromGatewayId,
        transfer.targetGatewayId === toGatewayId, preflight.configRevision === expectedSystemConfigCommit,
        preflight.targetPodUid === targetPod.uid, Array.isArray(preflight.skippedSettings),
      ].every(Boolean)) {
    throw new Error("automatic Shared rebuild has no complete checkpoint and target preflight");
  }
  const restore = { targetEpoch, expectedSystemConfigCommit, workspaceCommits, schedule };
  return restore;
}

function currentSharedDispatch(fence: unknown, intent: Readonly<Record<string, unknown>>): boolean {
  if (!fence || typeof fence !== "object") return false;
  const current = fence as Record<string, unknown>;
  return current.phase === "dispatched" && current.attemptId === intent.attemptId &&
    current.operationId === intent.operationId && current.assignmentEpoch === intent.assignmentEpoch &&
    isDeepStrictEqual(current.plannedSharedRestore, intent.plannedSharedRestore) &&
    isDeepStrictEqual(current.sharedSourceExclusion, intent.sharedSourceExclusion);
}

export async function recordAutomaticSharedPreflight(
  store: PlatformStateStore, claim: AutomaticSharedClaim,
  report: { configRevision: string; skippedSettings: unknown }, now = Date.now(),
): Promise<void> {
  await store.transaction({ label: "automatic-shared-rebuild.preflight" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = scope;
    const saved = op.sourceRuntimeRecovery;
    const retargeted = isRetargetedSharedRebuildAfterExclusion(op);
    const [source, user, targetMatches, sourceMatches] = await Promise.all([
      tx.gateways.assignments.get(fromGatewayId, uid), tx.users.records.get(uid),
      automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now),
      retargeted
        ? Promise.resolve(true)
        : automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
    ]);
    const skippedSettings = normalizeDurableConfigOmissions(report.skippedSettings);
    const exclusionAllowed = retargeted || (saved?.sharedSourceExclusionStarted === undefined && saved?.sharedSourceExclusionConfirmed === undefined);
    if (!saved || ![
      targetMatches, sourceMatches, exclusionAllowed, skippedSettings, !op.restoreAttempt, op.cutoverCommittedAt === undefined,
      saved.kind === DURABLE_REBUILD, saved.sharedSourceRollback === undefined, saved.sourceEpoch === expectedSourceEpoch,
      matchesHash(report.configRevision, CONFIG_COMMIT), report.configRevision === saved.expectedSystemConfigCommit,
      await ownsAutomaticSharedSource(tx, user, scope), holdsAutomaticSharedSource(source, scope),
    ].every(Boolean)) {
      throw new Error("automatic Shared rebuild preflight has lost its source checkpoint or exact destination");
    }
    const targetPreflight = { configRevision: report.configRevision, skippedSettings, targetPodUid: targetPod.uid };
    if (saved.targetPreflight !== undefined) {
      if (isDeepStrictEqual(saved.targetPreflight, targetPreflight)) return;
      throw new Error("automatic Shared rebuild immutable target preflight changed");
    }
    await tx.journal.operations.patch(claim.operationId, { sourceRuntimeRecovery: { ...saved, targetPreflight }, lastProgressAt: now },
      { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
  });
}

export async function beginAutomaticSharedExclusion(
  store: PlatformStateStore, claim: AutomaticSharedClaim, now = Date.now(),
): Promise<{ podUid: string; excludedAgentIds: string[] }> {
  return store.transaction({ label: "automatic-shared-rebuild.begin-exclusion" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = scope;
    const saved = op.sourceRuntimeRecovery;
    const preflight = saved?.targetPreflight as { configRevision?: unknown; targetPodUid?: unknown } | undefined;
    if (!saved || !preflight || typeof sourcePod.uid !== "string" || ![
      saved.sharedSourceRollback === undefined, saved.kind === DURABLE_REBUILD, saved.sourceEpoch === expectedSourceEpoch,
      preflight.configRevision === saved.expectedSystemConfigCommit, preflight.targetPodUid === targetPod.uid,
      !op.restoreAttempt, op.cutoverCommittedAt === undefined,
    ].every(Boolean)) {
      throw new Error("automatic Shared rebuild exclusion requires its persisted preflight");
    }
    const [user, source, target, sourceMatches, targetMatches, excludedAgentIds] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.get(toGatewayId, uid),
      automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
      automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now), readSharedRebuildAgentIds(tx, uid, slug),
    ]);
    if (![sourceMatches, targetMatches, target === null,
      await ownsAutomaticSharedSource(tx, user, scope), holdsAutomaticSharedSource(source, scope)].every(Boolean)) {
      throw new Error("automatic Shared rebuild lost source exclusion authority");
    }
    const exclusion = { podUid: sourcePod.uid, excludedAgentIds };
    if (saved.sharedSourceExclusionStarted !== undefined) {
      if (isDeepStrictEqual(saved.sharedSourceExclusionStarted, exclusion)) return exclusion;
      throw new Error("automatic Shared rebuild source exclusion scope changed");
    }
    if (op.cancellationRequestedAt !== undefined) throw new Error("automatic Shared rebuild was cancelled before source exclusion");
    if (!source || (await readSharedTranscriptStores(tx, source)).stale.length) {
      throw new SharedStoreConflict("Shared transcript source changed before exclusion");
    }
    await tx.journal.operations.patch(claim.operationId, {
      sourceRuntimeRecovery: { ...saved, sharedSourceExclusionStarted: exclusion }, lastProgressAt: now,
    }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
    return exclusion;
  });
}

export async function recordAutomaticSharedSourceExclusion(
  store: PlatformStateStore, claim: AutomaticSharedClaim,
  exclusion: { podUid: string; excludedAgentIds: string[] }, now = Date.now(),
): Promise<void> {
  await store.transaction({ label: "automatic-shared-rebuild.confirm-exclusion" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, fromGatewayId, sourcePod } = scope;
    const recovery = op.sourceRuntimeRecovery;
    const [user, assignment] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.get(fromGatewayId, uid),
    ]);
    if (!recovery || ![
      isDeepStrictEqual(recovery.sharedSourceExclusionStarted, exclusion), sourcePod.uid === exclusion.podUid,
      !op.restoreAttempt, op.cutoverCommittedAt === undefined, await ownsAutomaticSharedSource(tx, user, scope),
      holdsAutomaticSharedSource(assignment, scope),
    ].every(Boolean)) throw new Error("automatic Shared source exclusion acknowledgement changed");
    if (recovery.sharedSourceExclusionConfirmed !== undefined) {
      if (isDeepStrictEqual(recovery.sharedSourceExclusionConfirmed, exclusion)) return;
      throw new Error("automatic Shared source exclusion acknowledgement scope changed");
    }
    await tx.journal.operations.patch(claim.operationId, {
      sourceRuntimeRecovery: { ...recovery, sharedSourceExclusionConfirmed: exclusion }, lastProgressAt: now,
    }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
  });
}

export const SHARED_ROLLBACK_RETRY_MUTATION = "retry-rolled-back-shared-rebuild";
const SHARED_SOURCE_RESTORED = "automatic Shared rebuild restored its original source";

export class SharedRebuildRetryRefused extends Error {
  override name = "SharedRebuildRetryRefused";
}

function sharedRebuildRetryId(operationId: string): string {
  return "placement-" + createHash("sha256").update("shared-rebuild-retry\0").update(operationId).digest("hex").slice(0, 32);
}

function completedSharedCompensation(op: OperationRecord): boolean {
  const recovery = op.sourceRuntimeRecovery;
  const last = op.attemptHistory?.at(-1);
  const steps = last?.steps ?? [];
  const scheduler = steps.filter(step => step.name === "resume-source-scheduler");
  const ingress = steps.filter(step => step.name === "resume-source-ingress");
  const schedulerAt = scheduler[0]?.completedAt, ingressAt = ingress[0]?.completedAt;
  return Boolean(last && typeof schedulerAt === "number" && typeof ingressAt === "number" && [
    op.kind === MIGRATE_USER, op.origin === "automatic", op.createdBy === PLACEMENT_MIGRATION_ACTOR,
    op.input.source === CONTINUOUS_PLACEMENT_SOURCE, op.input.durableRebuild === true, op.input.durableRecovery !== true,
    op.status === "failed", op.rolledBack === true, op.error === SHARED_SOURCE_RESTORED,
    op.startedAt === last.startedAt, op.completedAt === last.completedAt, op.attempts === last.attempt,
    last.classification === "terminal", last.error === SHARED_SOURCE_RESTORED,
    scheduler.length === 1, ingress.length === 1, scheduler[0]?.status === "done", ingress[0]?.status === "done",
    Number.isSafeInteger(schedulerAt), Number.isSafeInteger(ingressAt),
    last.startedAt <= schedulerAt, schedulerAt <= ingressAt, ingressAt <= last.completedAt,
    !steps.some(step => step.name === "exclude-source" || step.name === "restore-target"),
    recovery?.sharedSourceRollback === "complete", recovery?.sharedSourceExclusionStarted === undefined,
    recovery?.sharedSourceExclusionConfirmed === undefined, op.restoreAttempt === undefined,
    op.restoreRuntimeRecovery === undefined, op.cutoverCommittedAt === undefined, op.schedulerHandoff === undefined,
    op.schedulerHandoffReleased === undefined, op.schedulerHandoffLost === undefined, op.userMigrationV2 === undefined,
    op.sourceTransferExecution === undefined, op.cancellationRequestedAt === undefined, op.supersededBy === undefined,
    !op.progress?.length,
  ].every(Boolean));
}

function readCompensatedSharedRebuild(op: Stored<OperationRecord> | null) {
  if (!op || !completedSharedCompensation(op)) throw new SharedRebuildRetryRefused("operation has no verified completed Shared source rollback");
  let scope: ReturnType<typeof readAutomaticSharedSelection>;
  try {
    scope = readAutomaticSharedSelection(op);
  } catch {
    throw new SharedRebuildRetryRefused("operation has no exact Shared writer selection");
  }
  const { uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourcePod, targetPod } = scope;
  const predecessor = op.input.sharedRebuildRetryOf;
  const identity = typeof predecessor === "string" ? sharedRebuildRetryId(predecessor) :
    continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: expectedSourceEpoch });
  if (op.id !== identity || op.inputUid !== uid || op.gatewayId !== toGatewayId || sourcePod.uid === targetPod.uid) {
    throw new SharedRebuildRetryRefused("operation has no exact Shared placement identity");
  }
  return scope;
}

type CompensatedSharedRebuild = ReturnType<typeof readCompensatedSharedRebuild>;

function matchesSharedRetryChild(child: Stored<OperationRecord>, previous: CompensatedSharedRebuild): boolean {
  const { uid, slug, fromGatewayId, toGatewayId, op } = previous;
  return [child.kind === MIGRATE_USER, child.origin === "automatic", child.createdBy === PLACEMENT_MIGRATION_ACTOR,
    child.id === sharedRebuildRetryId(op.id), child.inputUid === uid, child.gatewayId === toGatewayId,
    child.input.uid === uid, child.input.userSlug === slug, child.input.fromGatewayId === fromGatewayId,
    child.input.toGatewayId === toGatewayId, child.input.source === CONTINUOUS_PLACEMENT_SOURCE,
    child.input.sharedRebuildRetryOf === op.id, typeof child.input.sharedRebuildRetryAuditId === "string",
  ].every(Boolean);
}

function completedRollbackStep(op: Stored<OperationRecord>, name: string, status: "done" | "failed"): number | undefined {
  const steps = op.attemptHistory?.at(-1)?.steps.filter(step => step.name === name) ?? [];
  const [step] = steps;
  return steps.length === 1 && step?.status === status && validClaimStart(step.completedAt) ? step.completedAt : undefined;
}

function savedRollbackCheckpointMatches(previous: CompensatedSharedRebuild, savedAt: number): boolean {
  const { op, expectedSourceEpoch } = previous;
  const saved = op.sourceRuntimeRecovery;
  const scheduleAt = completedRollbackStep(op, "save-schedules", "done");
  const sourceAt = completedRollbackStep(op, "save-source", "done");
  const failedPreflightAt = completedRollbackStep(op, "preflight-target", "failed");
  const resumeAt = completedRollbackStep(op, "resume-source-scheduler", "done");
  const flushAt = saved?.flushStartedAt;
  if (!validClaimStart(scheduleAt) || !validClaimStart(sourceAt) || !validClaimStart(failedPreflightAt) ||
      !validClaimStart(resumeAt) || !validClaimStart(flushAt) || !validClaimStart(op.startedAt)) return false;
  return [saved?.kind === DURABLE_REBUILD, saved?.sourceEpoch === expectedSourceEpoch, saved?.savedAt === savedAt,
    saved?.targetPreflight === undefined, matchesHash(saved?.expectedSystemConfigCommit, CONFIG_COMMIT),
    parseWorkspaceCheckpoint(saved?.workspaceCommits) !== null, op.startedAt <= scheduleAt, scheduleAt <= flushAt,
    flushAt <= sourceAt, sourceAt <= savedAt, savedAt <= failedPreflightAt, failedPreflightAt <= resumeAt,
  ].every(Boolean);
}

function compensatedScheduleTransferMatches(previous: CompensatedSharedRebuild, transfer: ScheduleTransferDoc | null): boolean {
  if (!transfer) return isDeepStrictEqual(previous.op.sourceRuntimeRecovery, { sharedSourceRollback: "complete" });
  const { op, slug, fromGatewayId, toGatewayId } = previous;
  const migrationId = `mig-${op.id}`;
  const schedule = parseScheduleCheckpoint(transfer.nativeExport?.snapshot);
  if (!schedule) return false;
  return [transfer.migrationId === migrationId, schedule.operationId === migrationId, transfer.slug === slug,
    transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === toGatewayId,
    isDeepStrictEqual(transfer.nativeExport?.agentIds, schedule.agentIds), schedule.jobs.every(job => schedule.agentIds.includes(job.agentId)),
    Array.isArray(transfer.records) && transfer.records.length === 0, Array.isArray(transfer.skipped) && transfer.skipped.length === 0,
    transfer.restoreAttemptedTo === undefined, transfer.restoreAttemptedAt === undefined, transfer.restoredTo === undefined,
    transfer.restoredAt === undefined, transfer.restoreFailures === undefined,
    savedRollbackCheckpointMatches(previous, transfer.snapshotAt),
  ].every(Boolean);
}

async function requireCompensatedSharedAuthority(tx: PlatformStateTransaction, previous: CompensatedSharedRebuild,
  now: number, child?: Stored<OperationRecord>): Promise<void> {
  await requireClientPlacementOwner(tx);
  const { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = previous;
  const [user, assignments, sourceMatches, targetMatches, sourceRoot, sourceRuntime, targetRuntime, transfer, active] = await Promise.all([
    tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
    automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
    automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now),
    tx.gateways.roots.get(fromGatewayId), tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(toGatewayId),
    tx.users.scheduleTransfers.get(uid, `mig-${op.id}`), tx.journal.operations.listForUid(uid, { statuses: ["pending", "running"] }),
  ]);
  const [assignment] = assignments;
  const sourceHeartbeat = sourceRuntime?.heartbeat, targetHeartbeat = targetRuntime?.heartbeat;
  if (!user || !assignment || !sourceHeartbeat || !targetHeartbeat || ![
    sourceMatches, targetMatches, sourceRoot?.desiredRelease === sourceRelease.release, compensatedScheduleTransferMatches(previous, transfer),
    active.every(candidate => candidate.id === child?.id),
    assignments.length === 1, assignment.gatewayId === fromGatewayId, assignment.slug === slug, assignment.state === "serving",
    assignment.epoch === expectedSourceEpoch, assignment.updatedByOperationId === op.id, assignment.sharedSurgeForwardRecovery === undefined,
    sourceHeartbeat.mountedCustomers.includes(slug), !targetHeartbeat.mountedCustomers.includes(slug),
    !targetHeartbeat.migratingIn?.includes(slug), automaticSharedUserMatches(user, slug, fromGatewayId),
    hasOnlyAutomaticSharedSourceFences(user), await readNativeSchedulerRetirementCustody(tx, user) === "confirmed",
  ].every(Boolean)) throw new SharedRebuildRetryRefused("Shared rebuild rollback no longer has its original sole source and empty target");
}

export async function retryRolledBackSharedRebuild(tx: PlatformStateTransaction, {
  operationId, auditId, now,
}: { operationId: string; auditId?: string; now: number }): Promise<{ operationId: string; retryOperationId: string }> {
  const previous = readCompensatedSharedRebuild(await tx.journal.operations.get(operationId));
  const retryOperationId = sharedRebuildRetryId(operationId);
  const result = { operationId, retryOperationId };
  const existing = await tx.journal.operations.get(retryOperationId);
  if (existing) {
    if (!await isCompensatedSharedRebuildRetryParent(tx, existing, previous.op)) {
      throw new SharedRebuildRetryRefused("Shared rebuild retry identity is already in use");
    }
    return result;
  }
  await requireCompensatedSharedAuthority(tx, previous, now);
  if (!auditId) return result;
  await requireSharedRetryAudit(tx, auditId, result);
  const { uid, slug, fromGatewayId, toGatewayId } = previous;
  await tx.journal.operations.create({
    id: retryOperationId, gatewayId: toGatewayId, inputUid: uid, kind: MIGRATE_USER, origin: "automatic",
    createdBy: PLACEMENT_MIGRATION_ACTOR, status: "pending", createdAt: now, startedAt: null, completedAt: null, steps: [],
    input: { uid, userSlug: slug, fromGatewayId, toGatewayId, source: CONTINUOUS_PLACEMENT_SOURCE,
      sharedRebuildRetryOf: operationId, sharedRebuildRetryAuditId: auditId },
  });
  return result;
}

async function requireSharedRetryAudit(tx: PlatformStateTransaction, auditId: string,
  { operationId, retryOperationId }: { operationId: string; retryOperationId: string }): Promise<void> {
  const audit = await tx.journal.audits.get(auditId);
  if (audit?.mutation.kind !== SHARED_ROLLBACK_RETRY_MUTATION || audit.target.operationId !== operationId ||
      audit.target.retryOperationId !== retryOperationId || !audit.actor || audit.forced || !audit.actionClaimId ||
      !((audit.status === "in-progress" && audit.lifecycleStage === "action-started") ||
        (audit.status === "completed" && audit.outcome === "completed"))) {
    throw new SharedRebuildRetryRefused("Shared rebuild retry has no exact operator audit");
  }
}

export async function isCompensatedSharedRebuildRetryParent(tx: PlatformStateTransaction, child: Stored<OperationRecord>,
  parent: Stored<OperationRecord>): Promise<boolean> {
  try {
    const previous = readCompensatedSharedRebuild(parent);
    const auditId = child.input.sharedRebuildRetryAuditId;
    if (typeof auditId !== "string" || !matchesSharedRetryChild(child, previous)) return false;
    await requireSharedRetryAudit(tx, auditId, { operationId: parent.id, retryOperationId: child.id });
    return true;
  } catch (error) {
    if (error instanceof SharedRebuildRetryRefused) return false;
    throw error;
  }
}

async function assertCompensatedSharedRetryClaim(tx: PlatformStateTransaction, op: Stored<OperationRecord>, selection: {
  sourceAssignmentEpoch: number; source: { podUid: string; podName: string; release: SharedRebuildRelease };
  target: { podUid: string; podName: string; release: SharedRebuildRelease };
}, now: number): Promise<void> {
  const { sharedRebuildRetryOf, sharedRebuildRetryAuditId } = op.input;
  if (typeof sharedRebuildRetryOf !== "string" || typeof sharedRebuildRetryAuditId !== "string") {
    throw new SharedRebuildRetryRefused("Shared rebuild retry has no operator audit");
  }
  const previous = readCompensatedSharedRebuild(await tx.journal.operations.get(sharedRebuildRetryOf));
  if (!matchesSharedRetryChild(op, previous) || ![selection.sourceAssignmentEpoch === previous.expectedSourceEpoch,
        selection.source.podUid === previous.sourcePod.uid, selection.source.podName === previous.sourcePod.name,
        selection.target.podUid === previous.targetPod.uid, selection.target.podName === previous.targetPod.name,
        isDeepStrictEqual(selection.source.release, previous.sourceRelease), isDeepStrictEqual(selection.target.release, previous.targetRelease)].every(Boolean)) {
    throw new SharedRebuildRetryRefused("Shared rebuild retry no longer matches its audited original writer pair");
  }
  await requireSharedRetryAudit(tx, sharedRebuildRetryAuditId, { operationId: previous.op.id, retryOperationId: op.id });
  await requireCompensatedSharedAuthority(tx, previous, now, op);
}

function repairClaimCurrent(op: Stored<OperationRecord>, observed: OperationRecord) {
  const claimed = op.status === "running" && !!op.startedAt;
  const parked = op.status === "pending" && op.startedAt === null && isOperationStallParked(op) &&
    op.stallPark?.parkedAt === observed.stallPark?.parkedAt;
  return [claimed || parked, op.kind === MIGRATE_USER, op.input.source === CONTINUOUS_PLACEMENT_SOURCE,
    op.origin === "automatic", op.status === observed.status, op.startedAt === observed.startedAt,
    op.cancellationRequestedAt === undefined, op.cutoverCommittedAt === undefined,
    op.restoreAttempt?.freshRuntimeStoreReceipt === undefined].every(Boolean);
}

async function assertDispatchedReturnRepair(
  tx: PlatformStateTransaction, op: Stored<OperationRecord>, user: RebuildUser, assignments: readonly GatewayAssignment[], now: number,
) {
  const scope = readAutomaticSharedSelection(op);
  const { uid, slug, fromGatewayId, toGatewayId, sourcePod, targetPod } = scope;
  const source = assignments.find(a => a.gatewayId === fromGatewayId);
  const target = assignments.find(a => a.gatewayId === toGatewayId);
  if (op.input.durableRebuild !== true || !holdsAutomaticSharedSource(source, scope) ||
      typeof sourcePod.uid !== "string" || typeof targetPod.uid !== "string" ||
      assignments.length !== 2 || !target || target.slug !== slug) throw new SharedStoreConflict("Shared repair assignment changed");
  const { intent, exclusion } = readRetargetDispatchedState(op, scope, sourcePod.uid, targetPod.uid);
  await assertAutomaticSharedDispatchSourceFences(tx, user, op.id);
  assertExistingAutomaticSharedDispatch(scope, { target, intent, user, committed: false, exclusion });
  if (!isDeepStrictEqual(exclusion.excludedAgentIds, await readSharedRebuildAgentIds(tx, uid, slug)) ||
      !await automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: scope.sourceRelease }, "source", now) ||
      !await automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: scope.targetRelease }, "target", now)) {
    throw new SharedStoreConflict("Shared repair lost the excluded writer pair");
  }
}

async function readReturnRepair(
  tx: PlatformStateTransaction, observed: OperationRecord, now: number, servingEpoch?: number,
) {
  const op = await tx.journal.operations.get(observed.id);
  if (!op || !repairClaimCurrent(op, observed)) throw new SharedStoreConflict("Shared repair claim changed");
  const { uid, slug, fromGatewayId, toGatewayId } = automaticSharedIdentity(op.input);
  const [user, assignments] = await Promise.all([tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid)]);
  const source = assignments.find(a => a.gatewayId === fromGatewayId);
  if (!user || !source || source.slug !== slug || !automaticSharedUserMatches(user, slug, fromGatewayId)) {
    throw new SharedStoreConflict("Shared repair source changed");
  }
  const repair = await sharedReturnRepair(tx, source);
  if (!repair) return null;
  if (servingEpoch !== undefined) {
    if (![op.status === "running", !op.restoreAttempt, !op.sourceRuntimeRecovery, assignments.length === 1,
      source.epoch === servingEpoch, source.state === "serving", !source.sharedSurgeForwardRecovery,
      hasOnlyAutomaticSharedSourceFences(user), await readNativeSchedulerRetirementCustody(tx, user) === "confirmed",
      continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch: servingEpoch }) === op.id,
    ].every(Boolean)) throw new SharedStoreConflict("Shared repair requires the sole serving source");
  } else {
    await assertDispatchedReturnRepair(tx, op, user, assignments, now);
  }
  return { ...repair, dispatch: op.restoreAttempt };
}

export async function reconcileSharedReturnStores(
  store: PlatformStateStore, observed: OperationRecord, verify: VerifySharedStores, now: number,
  options: { servingEpoch?: number; resume?: (tx: PlatformStateTransaction) => Promise<void> } = {},
): Promise<boolean> {
  const { servingEpoch, resume } = options;
  const snapshot = await store.transaction({ label: "shared-return.inspect", readOnly: true },
    tx => readReturnRepair(tx, observed, now, servingEpoch));
  if (!snapshot) return false;
  return verify(snapshot.proof, () => store.transaction({ label: "shared-return.reconcile" }, async tx => {
    const current = await readReturnRepair(tx, observed, now, servingEpoch);
    if (!current || !isDeepStrictEqual(snapshot, current)) throw new SharedStoreConflict("Shared return inventory changed");
    if (observed.status === "pending") {
      if (!resume) throw new SharedStoreConflict("Parked repair requires an audited resume");
      await resume(tx);
    }
    const { uid, gatewayId, epoch } = current.source;
    for (const { revision: _revision, ...row } of current.stale) {
      await tx.users.agentStores.put(uid, { ...row, gatewayId, assignmentEpoch: epoch });
    }
    return true;
  }));
}

export async function armAutomaticSharedRebuild(
  store: PlatformStateStore,
  claim: AutomaticSharedClaim,
  selection: {
    sourceAssignmentEpoch: number;
    source: { podUid: string; podName: string; release: SharedRebuildRelease };
    target: { podUid: string; podName: string; release: SharedRebuildRelease };
  },
  now = Date.now(),
): Promise<void> {
  await store.transaction({ label: "automatic-shared-rebuild.arm" }, async tx => {
    const op = await tx.journal.operations.get(claim.operationId);
    const input = op?.input;
    const { source, target, sourceAssignmentEpoch } = selection;
    if (!op || !input || ![
      op.kind === MIGRATE_USER, op.origin === "automatic", op.status === "running", op.startedAt === claim.claimStartedAt,
      op.cancellationRequestedAt === undefined, input.source === CONTINUOUS_PLACEMENT_SOURCE, input.durableRecovery !== true,
      !op.restoreAttempt, !op.sourceRuntimeRecovery, !op.schedulerHandoff, !op.userMigrationV2, !op.sourceTransferExecution,
      op.cutoverCommittedAt === undefined, !op.progress?.length, source.podUid !== target.podUid,
      validEpoch(sourceAssignmentEpoch), validRelease(source.release), validRelease(target.release),
      source.release.payloadHash !== target.release.payloadHash,
    ].every(Boolean)) throw new Error("automatic Shared rebuild cannot replace existing custody");
    const { uid, slug, fromGatewayId, toGatewayId } = automaticSharedIdentity(input);
    if (input.sharedRebuildRetryOf !== undefined) {
      await assertCompensatedSharedRetryClaim(tx, op, selection, now);
    } else if (continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch }) !== op.id) {
      throw new Error("automatic Shared rebuild placement identity changed");
    }
    const [user, assignments, from, to, transfer] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      automaticSharedWriterMatches(tx, fromGatewayId, { uid: source.podUid, name: source.podName, release: source.release }, "source", now),
      automaticSharedWriterMatches(tx, toGatewayId, { uid: target.podUid, name: target.podName, release: target.release }, "target", now),
      tx.users.scheduleTransfers.get(uid, `mig-${claim.operationId}`),
    ]);
    const [assignment] = assignments;
    if (!user || !assignment || ![
      from, to, transfer === null, automaticSharedUserMatches(user, slug, fromGatewayId),
      hasOnlyAutomaticSharedSourceFences(user), assignments.length === 1, assignment.gatewayId === fromGatewayId,
      assignment.slug === slug, assignment.state === "serving", assignment.epoch === sourceAssignmentEpoch,
      assignment.sharedSurgeForwardRecovery === undefined,
    ].every(Boolean)) throw new Error("automatic Shared rebuild cannot take source custody");
    const retirement = await readNativeSchedulerRetirementCustody(tx, user);
    if (retirement === "missing-journal") {
      throw new SharedRetirementJournalMissingError("automatic Shared rebuild requires the prior native retirement journal");
    }
    if (retirement !== "confirmed") throw new Error("automatic Shared rebuild cannot take source custody");
    if ((await readSharedTranscriptStores(tx, assignment)).stale.length) {
      throw new SharedStoreConflict("Shared transcript source changed before quiescing");
    }
    await markAssignmentStateInTransaction(tx, { gatewayId: fromGatewayId, uid, slug, epoch: sourceAssignmentEpoch,
      state: "quiescing", updatedByOperationId: claim.operationId,
      expected: { state: "serving", updatedByOperationId: assignment.updatedByOperationId, updatedAt: assignment.updatedAt } }, now);
    await tx.journal.operations.patch(claim.operationId, { input: { ...input, durableRebuild: true, expectedSourceEpoch: sourceAssignmentEpoch,
      sourcePodUid: source.podUid, sourcePodName: source.podName, sourceRelease: source.release, targetRelease: target.release,
      plannedSharedRestore: { targetPodUid: target.podUid, targetPodName: target.podName } },
      lastProgressAt: now,
    }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
  });
}

export async function canRestoreAutomaticSharedSourceAgentStores(
  store: PlatformStateStore,
  claim: AutomaticSharedClaim,
  now = Date.now(),
): Promise<boolean> {
  return store.transaction({ label: "automatic-shared-rebuild.can-restore-source-stores", readOnly: true }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, fromGatewayId, sourceRelease, sourcePod } = scope;
    const saved = op.sourceRuntimeRecovery;
    if (op.restoreAttempt || op.cutoverCommittedAt !== undefined || saved?.sharedSourceExclusionStarted !== undefined ||
        saved?.sharedSourceRollback === "complete") {
      return false;
    }
    const [user, assignments, originalWriter] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease, requireReady: false }, "source", now),
    ]);
    const [source] = assignments;
    return Boolean(originalWriter && assignments.length === 1 &&
      await ownsAutomaticSharedSource(tx, user, scope) && holdsAutomaticSharedSource(source, scope));
  });
}

export async function setAutomaticSharedSourceRollback(
  store: PlatformStateStore, claim: AutomaticSharedClaim, phase: "start" | "complete", now = Date.now(),
): Promise<boolean> {
  return store.transaction({ label: "automatic-shared-rebuild.rollback" }, async tx => {
    const scope = await readAutomaticSharedClaim(tx, claim);
    const { op, uid, slug, fromGatewayId, expectedSourceEpoch, sourceRelease, sourcePod } = scope;
    const saved = op.sourceRuntimeRecovery;
    if (op.restoreAttempt || op.cutoverCommittedAt !== undefined || saved?.sharedSourceExclusionStarted !== undefined) return false;
    if (saved?.sharedSourceRollback === "complete") return true;
    const [user, assignments, originalWriter] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
    ]);
    const [source] = assignments;
    if (!originalWriter || assignments.length !== 1 || !await ownsAutomaticSharedSource(tx, user, scope) || !holdsAutomaticSharedSource(source, scope)) return false;
    if (phase === "complete") {
      if (saved?.sharedSourceRollback !== "started") throw new Error("automatic Shared source rollback has no dispatch");
      await markAssignmentStateInTransaction(tx, { gatewayId: fromGatewayId, uid, slug, epoch: expectedSourceEpoch,
        state: "serving", updatedByOperationId: claim.operationId,
        expected: { state: "quiescing", updatedByOperationId: claim.operationId, updatedAt: source.updatedAt },
      }, now);
    }
    await tx.journal.operations.patch(claim.operationId, { sourceRuntimeRecovery: { ...saved, sharedSourceRollback: phase === "start" ? "started" : "complete" },
      lastProgressAt: now,
    }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
    return true;
  });
}

export const PARKED_DURABLE_REBUILD_ROLLBACK_FENCE = "parked-durable-rebuild-rollback";

export class DurableRebuildRollbackRefused extends Error {
  override name = "DurableRebuildRollbackRefused";
}

interface DurableRebuildRollbackPlan {
  operationId: string;
  uid: string;
  sourceGatewayId: string;
  targetGatewayId: string;
  sourceAssignmentEpoch: number;
  targetAssignmentEpoch: number;
  parkedAt: number;
}

type DurableRebuildRollbackPhase = "armed" | "target-excluded" | "scheduler-resumed" | "ingress-resumed" | "complete";

interface DurableRebuildRollbackReceipt {
  plan: DurableRebuildRollbackPlan;
  auditId: string;
  phase: DurableRebuildRollbackPhase;
  startedAt: number;
  sourceRelease: number;
  sourcePayloadHash: string;
  sourceOpenClawBuild: string;
  sourceStoreInventoryHash: string;
  targetExclusion?: DurableRebuildRollbackExclusion;
}

interface DurableRebuildRollbackExclusion {
  instanceId: string;
  bootDiskId: string;
  homeDiskId: string;
  status: "TERMINATED";
  observedAt: number;
}

interface DurableRebuildRollbackRequest {
  operationId: string;
  now: number;
  approval?: Omit<DurableRebuildRollbackPlan, "operationId"> & { actor: string; reason: string; auditId: string };
}

function requireRollback(condition: unknown, message: string): asserts condition {
  if (!condition) throw new DurableRebuildRollbackRefused(message);
}

function rollbackPhase(op: OperationRecord): DurableRebuildRollbackReceipt | undefined {
  return op.sourceRuntimeRecovery?.parkedRollback as DurableRebuildRollbackReceipt | undefined;
}

function rebuildRollbackFence(gatewayId: string, receipt: DurableRebuildRollbackReceipt) {
  return { gatewayId, kind: PARKED_DURABLE_REBUILD_ROLLBACK_FENCE, attemptId: receipt.plan.operationId,
    auditId: receipt.auditId, startedAt: receipt.startedAt, phase: "owned" };
}

function rollbackPlanMatches(plan: DurableRebuildRollbackPlan, approval: NonNullable<DurableRebuildRollbackRequest["approval"]>) {
  const { actor, reason, auditId, ...approved } = approval;
  return !!actor.trim() && !!reason.trim() && !!auditId &&
    isDeepStrictEqual(plan, { ...approved, operationId: plan.operationId });
}

async function originalRollbackStoreInventory(tx: PlatformStateTransaction, input: DurableRebuildRequest): Promise<string> {
  const rows = await tx.users.agentStores.list(input.uid);
  requireRollback(rows.some(row => row.kind === "agent") &&
    rows.every(row => row.gatewayId === input.fromGatewayId &&
      (row.assignmentEpoch === null || row.assignmentEpoch === input.expectedSourceEpoch)),
  "Durable rebuild rollback lacks original source store custody");
  const identities = rows.map(row => {
    const name = row.kind === "agent" ? row.agentId : null;
    return JSON.stringify([row.kind, row.kind === "auxiliary" ? row.family : name, row.schema, row.storeId]);
  });
  return createHash("sha256").update(JSON.stringify(identities.sort())).digest("hex");
}

async function readParkedRollbackPlacement(tx: PlatformStateTransaction, op: Stored<OperationRecord>) {
  let input: DurableRebuildRequest;
  let state: RebuildState;
  let parkedAt: number;
  try {
    parkedAt = assertResumableParkedOperation(op, op.id).parkedAt;
    input = readDurableRebuildRequest({ ...op, startedAt: durableRebuildClaimStartedAt(op, "pending") });
    state = await readRebuild(tx, input, "pending");
  } catch {
    throw new DurableRebuildRollbackRefused("A parked exact precommit isolated rebuild is required");
  }
  return { parkedAt, input, state };
}

async function readParkedIsolatedRollback(tx: PlatformStateTransaction, op: Stored<OperationRecord>) {
  const { parkedAt, input, state } = await readParkedRollbackPlacement(tx, op);
  const { user, source, target, sourceWriter, targetVm, saved, transfer } = state;
  const intent = op.restoreAttempt;
  const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
  const assignments = await tx.gateways.assignments.listForUid(input.uid);
  const sourceRelease = source.liveRelease;
  requireRollback(input.sourceInstanceId && "instanceId" in sourceWriter && saved && schedule && sourceRelease !== null &&
    intent?.phase === "dispatched", "Rollback requires a saved isolated source and dispatched target");
  requireRollback([
    op.origin === "operator", !rollbackPhase(op), op.cutoverCommittedAt === undefined, op.cancellationRequestedAt === undefined,
    intent.freshRuntimeStoreReceipt === undefined, !target.runtimeRestartFence, !target.retirementClaim,
    sourceRelease === source.desiredRelease, transfer?.restoredAt === undefined, transfer?.restoredTo === undefined,
  ].every(Boolean), "Rollback requires the original isolated source and an uncommitted target with no fresh store receipt");
  requireRollback([
    assignments.length === 2, isOwnQuiesce(state, input), savedExclusionMatches(state, input, sourceWriter, schedule),
    unsettledUserFences(user.fences).every(name => ["migration", "restoreFence", "computerRecovery"].includes(name)),
    sourceLeaseMatches(user, input, op), targetLeaseMatches(target, user),
  ].every(Boolean), "Rollback source, destination or lease ownership changed");
  const fence = user.fences.restoreFence;
  requireRollback(fence && isDeepStrictEqual(fence, intent), "Rollback target does not own its exact dispatched restore");
  try {
    requireRollback(resumeReservedRebuild(state, input, sourceWriter, input.expectedSourceEpoch + 1), "Target already committed");
    await assertExcludedRebuildSource(tx, user, input, sourceWriter);
  } catch {
    throw new DurableRebuildRollbackRefused("Rollback assignment or exclusion scope changed");
  }
  const artifact = await readGatewayArtifactInStore(tx, source.gatewayId, sourceRelease);
  requireRollback(artifact, "Original source artifact is missing");
  requireRollback([
    matchesHash(artifact.openclawSourceSha, SOURCE_SHA), saved.disks.sourceHomeDiskId === state.sourceHome?.id,
    saved.disks.targetHomeDiskId === state.candidateHome.home?.id, targetVm.instanceId === input.targetInstanceId,
  ].every(Boolean), "Original source artifact or retained disk custody cannot be verified");
  const plan = { operationId: op.id, uid: input.uid, sourceGatewayId: input.fromGatewayId,
    targetGatewayId: input.toGatewayId, sourceAssignmentEpoch: input.expectedSourceEpoch, targetAssignmentEpoch: input.expectedSourceEpoch + 1, parkedAt };
  return { plan, source, target, fence, sourceRelease, artifact, sourceStoreInventoryHash: await originalRollbackStoreInventory(tx, input) };
}

async function assertNoRunningRollbackVmConflict(tx: PlatformStateTransaction, plan: DurableRebuildRollbackPlan) {
  const operationTouchesEndpoint = (operation: OperationRecord) => {
    if (operation.kind !== "gateway-vm") return false;
    const gateways = [operation.gatewayId, operation.input.gatewayId, operation.input.expectedGatewayId];
    return gateways.includes(plan.sourceGatewayId) || gateways.includes(plan.targetGatewayId) || operation.input.ownerUid === plan.uid;
  };
  requireRollback(!(await tx.journal.operations.listByStatus(["running"])).some(operationTouchesEndpoint),
    "A VM operation is already running for this rollback owner or gateway");
}

export async function requestDurableRebuildRollback(
  tx: PlatformStateTransaction, { operationId, now, approval }: DurableRebuildRollbackRequest,
): Promise<DurableRebuildRollbackPlan> {
  const op = await tx.journal.operations.get(operationId);
  requireRollback(op, "Operation does not exist");
  const { plan, source, target, fence, sourceRelease, artifact, sourceStoreInventoryHash } = await readParkedIsolatedRollback(tx, op);
  if (!approval) return plan;
  requireRollback(rollbackPlanMatches(plan, approval), "Rollback approval is stale or belongs to another scope");
  await assertNoRunningRollbackVmConflict(tx, plan);
  const receipt: DurableRebuildRollbackReceipt = { plan, auditId: approval.auditId, phase: "armed",
    startedAt: now, sourceRelease, sourceStoreInventoryHash, sourceOpenClawBuild: artifact.openclawSourceSha!, sourcePayloadHash: releasePayloadHash(artifact) };
  await resumeParkedOperationInTransaction(tx, { operationId, parkedAt: plan.parkedAt, actor: approval.actor,
    reason: approval.reason, auditId: approval.auditId, now });
  await tx.gateways.roots.compareAndSetRuntimeRestartFence(source.gatewayId, null, rebuildRollbackFence(source.gatewayId, receipt));
  await tx.gateways.roots.compareAndSetRuntimeRestartFence(target.gatewayId, null, rebuildRollbackFence(target.gatewayId, receipt));
  await tx.gateways.roots.patch(target.gatewayId, { desiredStatus: "paused", updatedBy: op.id, updatedAt: now });
  await tx.users.records.setFence(plan.uid, "restoreFence", { clear: true }, fence);
  await tx.journal.operations.patch(op.id, { sourceRuntimeRecovery: { ...op.sourceRuntimeRecovery, parkedRollback: receipt } },
    { status: ["pending"], startedAt: null });
  return plan;
}

export function hasDurableRebuildRollback(op: Pick<OperationRecord, "sourceRuntimeRecovery">) {
  return op.sourceRuntimeRecovery?.parkedRollback !== undefined;
}

function rollbackOperationScope(op: Stored<OperationRecord>) {
  const receipt = rollbackPhase(op);
  requireRollback(receipt && op.restoreAttempt, "Durable rebuild rollback receipt is missing");
  requireRollback([
    receipt.plan.operationId === op.id, op.origin === "operator", op.kind === MIGRATE_USER,
    op.input.source === "operator-durable-rebuild", op.cutoverCommittedAt === undefined,
    op.restoreAttempt.phase === "dispatched", op.restoreAttempt.freshRuntimeStoreReceipt === undefined,
    !!receipt.auditId, validClaimStart(receipt.startedAt),
  ].every(Boolean), "Durable rebuild rollback journal scope changed");
  const { plan } = receipt;
  const input = readDurableRebuildRequest({ ...op, startedAt: receipt.startedAt });
  requireRollback([
    plan.uid === input.uid, plan.sourceGatewayId === input.fromGatewayId, plan.targetGatewayId === input.toGatewayId,
    plan.sourceAssignmentEpoch === input.expectedSourceEpoch, plan.targetAssignmentEpoch === input.expectedSourceEpoch + 1, input.sourceInstanceId,
  ].every(Boolean), "Durable rebuild rollback placement changed");
  return { receipt, plan, input };
}

function exactRollbackTargetExclusion(exclusion: DurableRebuildRollbackExclusion | undefined,
  receipt: DurableRebuildRollbackReceipt, writer: DurableRebuildVm, disks: DurableRebuildDisks,
): exclusion is DurableRebuildRollbackExclusion {
  return exclusion?.status === "TERMINATED" && exclusion.instanceId === writer.instanceId &&
    exclusion.bootDiskId === disks.targetBootDiskId && exclusion.homeDiskId === disks.targetHomeDiskId &&
    exclusion.observedAt >= receipt.startedAt;
}

function rollbackAssignmentMatches(assignment: GatewayAssignment | undefined, state: GatewayAssignment["state"],
  epoch: number, input: DurableRebuildRequest,
) {
  return assignment?.state === state && assignment.slug === input.slug &&
    assignment.epoch === epoch && assignment.updatedByOperationId === input.operationId;
}

function assertRollbackAssignments(assignments: readonly GatewayAssignment[], receipt: DurableRebuildRollbackReceipt,
  input: DurableRebuildRequest, source: GatewayAssignment, target: GatewayAssignment | undefined,
) {
  const armed = receipt.phase === "armed";
  const targetMatches = armed ? rollbackAssignmentMatches(target, "migrating", receipt.plan.targetAssignmentEpoch, input) : !target;
  requireRollback([
    ["armed", "target-excluded", "scheduler-resumed", "ingress-resumed", "complete"].includes(receipt.phase),
    assignments.length === (armed ? 2 : 1), targetMatches,
    rollbackAssignmentMatches(source, armed ? "quiescing" : "serving", receipt.plan.sourceAssignmentEpoch, input),
    !source.sharedSurgeForwardRecovery, !target?.sharedSurgeForwardRecovery,
  ].every(Boolean), "Durable rebuild rollback assignment changed");
}

function assertRollbackRoots(source: GatewayRoot, target: GatewayRoot, input: DurableRebuildRequest,
  receipt: DurableRebuildRollbackReceipt,
) {
  const complete = receipt.phase === "complete";
  requireRollback([
    isolatedRebuildRootOwnsUser(source, input), isolatedRebuildRootOwnsUser(target, input), !source.retirementClaim, !target.retirementClaim,
    source.desiredRelease === receipt.sourceRelease, source.liveRelease === receipt.sourceRelease,
    target.desiredRelease === input.targetRelease.release, target.liveRelease === input.targetRelease.release,
    source.desiredStatus === (receipt.phase === "armed" ? "paused" : "running"), target.desiredStatus === "paused",
    isDeepStrictEqual(source.runtimeRestartFence, complete ? undefined : rebuildRollbackFence(source.gatewayId, receipt)),
    isDeepStrictEqual(target.runtimeRestartFence, complete ? undefined : rebuildRollbackFence(target.gatewayId, receipt)),
  ].every(Boolean), "Durable rebuild rollback gateway restart fence changed");
}

function assertRollbackOwner(user: RebuildUser, target: GatewayRoot, scope: {
  op: Pick<OperationRecord, "input">; receipt: DurableRebuildRollbackReceipt; input: DurableRebuildRequest; sourceVm: DurableRebuildVm;
}) {
  const { op, receipt, input, sourceVm } = scope;
  const { migration, computerRecovery, restoreFence } = user.fences;
  const ownRecovery = [
    migration?.operationId === input.operationId, computerRecovery?.operationId === input.operationId,
    computerRecovery?.gatewayId === input.fromGatewayId, computerRecovery?.instanceId === sourceVm.instanceId,
    computerRecovery?.assignmentEpoch === input.expectedSourceEpoch,
  ].every(Boolean);
  requireRollback([
    user.slug === input.slug, user.gateway?.gatewayId === input.fromGatewayId, user.openclaw.status === "complete",
    user.openclaw.managedBy !== "operator", sourceLeaseMatches(user, input, op), targetLeaseMatches(target, user),
    accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }), !restoreFence,
    receipt.phase === "complete" ? !computerRecovery && !migration : ownRecovery,
    unsettledUserFences(user.fences).every(name => name === "migration" || name === "computerRecovery"),
  ].every(Boolean), "Durable rebuild rollback owner fences or active lease changed");
}

async function readRollbackPlacementRecords(tx: PlatformStateTransaction, op: Stored<OperationRecord>) {
  const { receipt, plan, input } = rollbackOperationScope(op);
  const [user, source, target, assignments, sourceRuntime, targetRuntime, transfer, sourceArtifact] = await Promise.all([
    tx.users.records.get(plan.uid), tx.gateways.roots.get(plan.sourceGatewayId), tx.gateways.roots.get(plan.targetGatewayId),
    tx.gateways.assignments.listForUid(plan.uid), tx.fleetRegistry.get(plan.sourceGatewayId),
    tx.fleetRegistry.get(plan.targetGatewayId), tx.users.scheduleTransfers.get(plan.uid, `mig-${op.id}`),
    readGatewayArtifactInStore(tx, plan.sourceGatewayId, receipt.sourceRelease),
  ]);
  const sourceAssignment = assignments.find(row => row.gatewayId === plan.sourceGatewayId);
  const targetAssignment = assignments.find(row => row.gatewayId === plan.targetGatewayId);
  const saved = savedRebuild(op);
  const sourceVm = scopedVm(sourceRuntime);
  const targetVm = scopedVm(targetRuntime);
  const candidate = readDurableRebuildCandidateHome(targetRuntime);
  const originalHome = readDurableRebuildHomeDisk(user?.home.homeDisk);
  requireRollback(user && source && target && sourceAssignment && sourceVm && targetVm && saved && originalHome,
    "Durable rebuild rollback lost original owner or writer custody");
  requireRollback(sourceArtifact && candidate?.home, "Durable rebuild rollback lost the source artifact or candidate home");
  return { receipt, input, user, source, target, assignments, sourceAssignment, targetAssignment, saved,
    sourceVm, targetVm, sourceRuntime, targetRuntime, sourceArtifact, candidate, candidateHome: candidate.home, originalHome, transfer };
}

async function readDurableRebuildRollbackState(tx: PlatformStateTransaction, op: Stored<OperationRecord>) {
  const { receipt, input, user, source, target, assignments, sourceAssignment, targetAssignment, saved,
    sourceVm, targetVm, sourceRuntime, targetRuntime, sourceArtifact, candidate, candidateHome, originalHome, transfer } =
    await readRollbackPlacementRecords(tx, op);
  requireRollback([
    candidate.phase === "preparing", sourceArtifact.openclawSourceSha === receipt.sourceOpenClawBuild,
    releasePayloadHash(sourceArtifact) === receipt.sourcePayloadHash,
    sourceRuntime?.release === receipt.sourceRelease, targetRuntime?.release === input.targetRelease.release,
  ].every(Boolean), "Durable rebuild rollback lost the exact artifact or retained home");
  const exclusion = receipt.targetExclusion;
  requireRollback(receipt.phase === "armed" ? exclusion === undefined : exactRollbackTargetExclusion(exclusion, receipt, targetVm, saved.disks),
    "Durable rebuild rollback target physical exclusion receipt changed");
  assertRollbackAssignments(assignments, receipt, input, sourceAssignment, targetAssignment);
  assertRollbackRoots(source, target, input, receipt);
  assertRollbackOwner(user, target, { op, receipt, input, sourceVm });
  const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
  requireRollback([
    candidateCustodyMatches(candidate, user, originalHome, input, op), durableRebuildAllowsSourceHome(user, source.gatewayId),
    sourceVm.instanceId === input.sourceInstanceId, targetVm.instanceId === input.targetInstanceId,
    isDeepStrictEqual(saved.source, sourceVm), isDeepStrictEqual(saved.target, targetVm),
    saved.disks.sourceHomeDiskId === originalHome.id, saved.disks.targetHomeDiskId === candidateHome.id,
    transfer?.sourceGatewayId === source.gatewayId, transfer?.targetGatewayId === target.gatewayId,
    transfer?.restoredAt === undefined, transfer?.restoredTo === undefined,
    schedule?.operationId === `mig-${op.id}`, schedule && durableScheduleApprovalHash(schedule) === input.approvedScheduleCheckpoint,
  ].every(Boolean), "Durable rebuild rollback writer, disk or scheduler custody changed");
  requireRollback(await originalRollbackStoreInventory(tx, input) === receipt.sourceStoreInventoryHash,
    "Durable rebuild rollback original store identities changed");
  return { receipt, input, user, source, target, sourceAssignment, targetAssignment,
    writers: { source: sourceVm, target: targetVm }, disks: saved.disks };
}

export async function assertDurableRebuildRollbackClaimable(tx: PlatformStateTransaction, op: Stored<OperationRecord>) {
  requireRollback(op.status === "pending" && op.startedAt === null, "Durable rebuild rollback is no longer pending");
  await readDurableRebuildRollbackState(tx, op);
}

async function readActiveDurableRebuildRollback(tx: PlatformStateTransaction, operationId: string, claimStartedAt: number) {
  const op = await tx.journal.operations.get(operationId);
  requireRollback(op?.status === "running" && op.startedAt === claimStartedAt && op.cancellationRequestedAt === undefined,
    "Durable rebuild rollback worker claim changed");
  return { op, ...await readDurableRebuildRollbackState(tx, op) };
}

export async function readDurableRebuildRollback(
  store: PlatformStateStore, operationId: string, claimStartedAt: number,
) {
  return store.transaction({ label: "durable-rebuild.rollback.read", readOnly: true }, tx =>
    readActiveDurableRebuildRollback(tx, operationId, claimStartedAt));
}

export async function recordDurableRebuildRollbackSourceBoot(
  store: PlatformStateStore, operationId: string, claimStartedAt: number,
  observed: DurableRebuildVm & { status: "RUNNING"; startedAt: number; internalIp: string; provisioningModel: "SPOT" | "STANDARD" | null },
  now: number,
): Promise<void> {
  await store.transaction({ label: "durable-rebuild.rollback.source-boot" }, async tx => {
    const state = await readActiveDurableRebuildRollback(tx, operationId, claimStartedAt);
    const { source, receipt, writers } = state;
    const recorded = await tx.fleetRegistry.get(source.gatewayId);
    requireRollback(receipt.targetExclusion && recorded?.vm, "Durable rebuild rollback lost boot custody");
    requireRollback([
      receipt.phase !== "complete", observed.instanceId === writers.source.instanceId, observed.name === writers.source.name,
      observed.zone === writers.source.zone, observed.status === "RUNNING", !!observed.internalIp,
      observed.startedAt >= receipt.targetExclusion.observedAt, observed.startedAt <= now,
      observed.startedAt >= (recorded.vm.startedAt ?? 0),
    ].every(Boolean), "Durable rebuild rollback source boot does not match its exclusion and custody");
    const previous = recorded.vm;
    if (previous.status === observed.status && previous.startedAt === observed.startedAt && previous.internalIp === observed.internalIp) return;
    await tx.fleetRegistry.patch(source.gatewayId, { vm: { ...previous, status: observed.status, startedAt: observed.startedAt,
      internalIp: observed.internalIp, provisioningModel: observed.provisioningModel, stopReason: null, updatedAt: now } },
    { revision: recorded.revision });
  });
}

export async function advanceDurableRebuildRollback(
  store: PlatformStateStore, { operationId, claimStartedAt, observedPhase, now, targetExclusion }: {
    operationId: string; claimStartedAt: number; observedPhase: DurableRebuildRollbackPhase;
    now: number; targetExclusion?: DurableRebuildRollbackExclusion;
  },
) {
  await store.transaction({ label: "durable-rebuild.rollback.advance" }, async tx => {
    const state = await readActiveDurableRebuildRollback(tx, operationId, claimStartedAt);
    const { op, receipt, source, target, sourceAssignment, targetAssignment, user } = state;
    requireRollback(receipt.phase === observedPhase && observedPhase !== "complete" && (observedPhase === "armed" || !targetExclusion), "Durable rebuild rollback phase changed");
    const { uid } = receipt.plan;
    const next = { armed: "target-excluded", "target-excluded": "scheduler-resumed",
      "scheduler-resumed": "ingress-resumed", "ingress-resumed": "complete" }[observedPhase];
    if (observedPhase === "armed") {
      requireRollback(targetAssignment && exactRollbackTargetExclusion(targetExclusion, receipt, state.writers.target, state.disks) &&
        targetExclusion.observedAt <= now,
      "Durable rebuild rollback requires exact physical target exclusion");
      await tx.gateways.assignments.delete(target.gatewayId, uid, { revision: targetAssignment.revision,
        epoch: targetAssignment.epoch, state: ["migrating"] });
      await tx.gateways.assignments.patch(source.gatewayId, uid, { state: "serving", updatedAt: now },
        { revision: sourceAssignment.revision, epoch: sourceAssignment.epoch, state: ["quiescing"] });
      await tx.gateways.roots.patch(source.gatewayId, { desiredStatus: "running", updatedAt: now, updatedBy: op.id }, { revision: source.revision });
    }
    if (observedPhase === "ingress-resumed") {
      const lease = user.activationLease;
      if (lease?.status === "active") {
        await tx.users.records.patchActivationLease(uid, { recoveryReadyAt: now },
          { leaseId: lease.leaseId, generation: lease.generation, status: ["active"] });
      }
      await tx.users.records.setFence(uid, "computerRecovery", { clear: true }, user.fences.computerRecovery ?? "absent");
      await tx.users.records.setFence(uid, "migration", { clear: true }, user.fences.migration ?? "absent");
      await tx.gateways.roots.compareAndSetRuntimeRestartFence(source.gatewayId, rebuildRollbackFence(source.gatewayId, receipt), null);
      await tx.gateways.roots.compareAndSetRuntimeRestartFence(target.gatewayId, rebuildRollbackFence(target.gatewayId, receipt), null);
    }
    await tx.journal.operations.patch(operationId, { lastProgressAt: now,
      sourceRuntimeRecovery: { ...op.sourceRuntimeRecovery, parkedRollback: { ...receipt, phase: next, ...(targetExclusion ? { targetExclusion } : {}) } },
      ...(next === "complete" ? { schedulerHandoffReleased: true, schedulerHandoffReleasedAt: now } : {}),
    }, { status: ["running"], startedAt: claimStartedAt, revision: op.revision });
  });
}

export function completedDurableRebuildRollback(op: OperationRecord, targetGatewayId: string,
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>,
): boolean {
  const receipt = rollbackPhase(op);
  return [
    op.kind === MIGRATE_USER, op.origin === "operator", op.status === "failed", op.rolledBack === true, op.cutoverCommittedAt === undefined,
    receipt?.phase === "complete", receipt?.plan.operationId === op.id, receipt?.plan.uid === candidate.uid,
    receipt?.plan.sourceGatewayId === candidate.sourceGatewayId, receipt?.plan.sourceAssignmentEpoch === candidate.sourceAssignmentEpoch,
    receipt?.plan.targetGatewayId === targetGatewayId, receipt?.targetExclusion?.status === "TERMINATED",
    receipt?.targetExclusion?.instanceId === candidate.instanceId, receipt?.targetExclusion?.homeDiskId === candidate.home?.id,
    op.input.targetInstanceId === candidate.instanceId, isDeepStrictEqual(op.input.targetRelease, candidate.targetRelease),
  ].every(Boolean);
}

export const SHARED_REBUILD_RETARGET_MUTATION = "retarget-shared-rebuild";

export class SharedRebuildRetargetRefused extends Error {
  override name = "SharedRebuildRetargetRefused";
  constructor(message: string, readonly status: 404 | 409 | 503 = 409) {
    super(message);
  }
}

export interface UncommittedFreshStoreCleanupPlan {
  oldTargetGatewayId: string;
  oldTargetPodUid: string;
  reservedAt: number;
  boundAt?: number;
  agentStoreShardId: string;
  sourceSchemas: string[];
  boundTargetSchemas?: string[];
}

export interface UncommittedFreshStoreCleanupOutcome {
  droppedSchemas: string[];
  revokedSourceSchemas: string[];
}

export interface SharedRebuildRetargetPlan {
  operationId: string;
  uid: string;
  slug: string;
  fromGatewayId: string;
  oldTargetGatewayId: string;
  toGatewayId: string;
  sourceAssignmentEpoch: number;
  targetAssignmentEpoch: number;
  parkedAt: number;
  oldTargetRelease: SharedRebuildRelease;
  targetRelease: SharedRebuildRelease;
  plannedSharedRestore: { targetPodUid: string; targetPodName: string };
  uncommittedFreshStoreCleanup?: UncommittedFreshStoreCleanupPlan;
}

export interface SharedRebuildRetargetApproval {
  actor: string;
  reason: string;
  auditId: string;
  expectedParkedAt: number;
  uncommittedFreshStoreCleanup?: UncommittedFreshStoreCleanupOutcome;
}

export interface RetargetSharedRebuildRequest {
  operationId: string;
  toGatewayId: string;
  now: number;
  approval?: SharedRebuildRetargetApproval;
}

export interface SharedRebuildRetargetResult extends SharedRebuildRetargetPlan {
  auditId?: string;
  park?: OperationStallPark;
  uncommittedFreshStoreCleanupResult?: UncommittedFreshStoreCleanupOutcome;
}

function requireRetarget(condition: unknown, message: string, status: 404 | 409 | 503 = 409): asserts condition {
  if (!condition) throw new SharedRebuildRetargetRefused(message, status);
}

function recordObject(value: unknown): Record<string, unknown> | undefined {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : undefined;
}

function nonEmptyText(value: unknown): value is string {
  return typeof value === "string" && value.length > 0;
}

function validRetargetMarker(
  retargeted: Record<string, unknown> | undefined,
  fromGatewayId: unknown,
  toGatewayId: unknown,
): boolean {
  return Boolean(retargeted && [
    nonEmptyText(fromGatewayId), nonEmptyText(toGatewayId), nonEmptyText(retargeted.toGatewayId),
    retargeted.toGatewayId !== toGatewayId, retargeted.toGatewayId !== fromGatewayId,
    nonEmptyText(retargeted.auditId), validClaimStart(retargeted.at),
  ].every(Boolean));
}

export function isRetargetedSharedRebuildAfterExclusion(
  op: Pick<OperationRecord, "input" | "restoreAttempt" | "sourceRuntimeRecovery" | "cutoverCommittedAt"> | null | undefined,
): boolean {
  if (!op || op.restoreAttempt !== undefined || op.cutoverCommittedAt !== undefined) return false;
  const saved = op.sourceRuntimeRecovery;
  const started = recordObject(saved?.sharedSourceExclusionStarted);
  const confirmed = recordObject(saved?.sharedSourceExclusionConfirmed);
  return Boolean(saved && started && confirmed && [
    saved.kind === DURABLE_REBUILD, saved.sharedSourceRollback === undefined,
    nonEmptyText(op.input.sourcePodUid),
    validRetargetMarker(recordObject(op.input.retargetedFrom), op.input.fromGatewayId, op.input.toGatewayId),
    started.podUid === op.input.sourcePodUid,
    Array.isArray(started.excludedAgentIds) && started.excludedAgentIds.length > 0,
    isDeepStrictEqual(started, confirmed),
  ].every(Boolean));
}

function assertRetargetOperationHeader(op: Stored<OperationRecord>, operationId: string): OperationStallPark {
  requireRetarget([
    op.kind === MIGRATE_USER, op.status === "pending", op.startedAt === null, op.completedAt === null,
    op.origin === "automatic", op.input.durableRebuild === true, op.input.source === CONTINUOUS_PLACEMENT_SOURCE,
    op.cutoverCommittedAt === undefined, op.cancellationRequestedAt === undefined,
    op.supersededBy === undefined, op.rolledBack !== true, op.schedulerHandoffReleased !== true,
    op.schedulerHandoffLost === undefined,
  ].every(Boolean), "Shared rebuild retarget requires a pending uncommitted automatic Shared durable rebuild");
  try {
    return assertResumableParkedOperation(op, operationId);
  } catch (error) {
    if (error instanceof ParkedOperationResumeRefused) {
      throw new SharedRebuildRetargetRefused(error.message);
    }
    throw error;
  }
}

function readRetargetSelection(op: Stored<OperationRecord>, toGatewayId: string) {
  let scope: ReturnType<typeof readAutomaticSharedSelection>;
  try {
    scope = readAutomaticSharedSelection(op);
  } catch {
    throw new SharedRebuildRetargetRefused("Shared rebuild operation has no exact writer selection");
  }
  const { uid, fromGatewayId, toGatewayId: oldTargetGatewayId, sourcePod, targetPod } = scope;
  const podsPresent = [sourcePod.uid, sourcePod.name, targetPod.uid, targetPod.name].every(nonEmptyText);
  const idsMatch = (op.inputUid === undefined || op.inputUid === uid) && (op.gatewayId === undefined || op.gatewayId === oldTargetGatewayId);
  requireRetarget(podsPresent && idsMatch, "Shared rebuild operation identity does not match its current target");
  const distinctTarget = isValidGatewayId(toGatewayId) && toGatewayId.startsWith("shared-") &&
    toGatewayId !== fromGatewayId && toGatewayId !== oldTargetGatewayId;
  requireRetarget(distinctTarget, "retarget destination must be a distinct shared-* gateway different from both source and current target");
  return { scope, sourcePodUid: sourcePod.uid as string, oldTargetPodUid: targetPod.uid as string };
}

const SAFE_PG_SCHEMA_NAME = /^[a-z_][a-z0-9_]{0,62}$/;

interface BoundReceiptAnchor {
  agentId: string;
  storeId: string;
  schema: string;
}

interface UncommittedFreshStoreReceipt {
  podUid: string;
  reservedAt: number;
  roster?: string[];
  sourceAnchors?: unknown[];
  bound?: {
    boundAt: number;
    anchors: BoundReceiptAnchor[];
    sourceAnchors: AgentStoreRecord[];
  };
}

function agentStoreRecordKey(record: AgentStoreRecord): string {
  if (record.kind === "agent") return record.agentId;
  return record.kind === "gateway-state" ? "_gateway-state" : `_gateway-${record.family}`;
}

function parseBoundReceiptAnchor(value: unknown): BoundReceiptAnchor | null {
  const row = recordObject(value);
  if (
    !row ||
    !nonEmptyText(row.agentId) ||
    !nonEmptyText(row.storeId) ||
    !nonEmptyText(row.schema) ||
    !SAFE_PG_SCHEMA_NAME.test(row.schema)
  ) {
    return null;
  }
  return { agentId: row.agentId, storeId: row.storeId, schema: row.schema };
}

function parseSourceReceiptCommon(row: Record<string, unknown>) {
  if (
    !nonEmptyText(row.storeId) ||
    !nonEmptyText(row.schema) ||
    !SAFE_PG_SCHEMA_NAME.test(row.schema) ||
    (row.gatewayId !== null && !nonEmptyText(row.gatewayId))
  ) {
    return null;
  }
  const validGeneration = row.generation === null || (typeof row.generation === "number" && Number.isSafeInteger(row.generation));
  const validEpoch = row.assignmentEpoch === null || (typeof row.assignmentEpoch === "number" && Number.isSafeInteger(row.assignmentEpoch));
  if (!validGeneration || !validEpoch || typeof row.recordedAt !== "number" || !Number.isSafeInteger(row.recordedAt)) {
    return null;
  }
  return {
    storeId: row.storeId,
    schema: row.schema,
    gatewayId: row.gatewayId as string | null,
    generation: row.generation as number | null,
    assignmentEpoch: row.assignmentEpoch as number | null,
    recordedAt: row.recordedAt,
  };
}

function parseSourceReceiptAnchor(value: unknown): AgentStoreRecord | null {
  const row = recordObject(value);
  if (!row) return null;
  const common = parseSourceReceiptCommon(row);
  if (!common) return null;
  if (row.kind === "agent" && nonEmptyText(row.agentId)) {
    return { kind: "agent", agentId: row.agentId, ...common };
  }
  if (row.kind === "gateway-state") {
    return { kind: "gateway-state", ...common };
  }
  if (row.kind === "auxiliary" && nonEmptyText(row.family)) {
    return { kind: "auxiliary", family: row.family as Extract<AgentStoreRecord, { kind: "auxiliary" }>["family"], ...common };
  }
  return null;
}

function sortBoundAnchors(anchors: readonly BoundReceiptAnchor[]): BoundReceiptAnchor[] {
  return [...anchors].sort((left, right) => {
    if (left.agentId === right.agentId) return 0;
    return left.agentId < right.agentId ? -1 : 1;
  });
}

function readBoundFreshStoreReceipt(receipt: Record<string, unknown>): NonNullable<UncommittedFreshStoreReceipt["bound"]> {
  requireRetarget(
    validClaimStart(receipt.boundAt) && (receipt.boundAt as number) >= (receipt.reservedAt as number),
    "Shared rebuild already bound fresh runtime stores with an invalid receipt",
  );
  const noUnsupportedAuxiliary = receipt.auxiliary === undefined || (Array.isArray(receipt.auxiliary) && receipt.auxiliary.length === 0);
  requireRetarget(
    (receipt.state === null || receipt.state === undefined) && noUnsupportedAuxiliary,
    "Shared rebuild bound fresh runtime store receipt contains unsupported non-agent stores",
  );
  const hasRoster = Array.isArray(receipt.roster) && receipt.roster.length > 0 && receipt.roster.every(nonEmptyText);
  const hasAnchors = Array.isArray(receipt.anchors) && receipt.anchors.length > 0;
  const hasSources = Array.isArray(receipt.sourceAnchors) && receipt.sourceAnchors.length > 0;
  requireRetarget(
    hasRoster && hasAnchors && hasSources,
    "Shared rebuild bound fresh runtime store receipt is missing roster, target anchors, or source anchors",
  );
  const parsedAnchors = (receipt.anchors as unknown[]).map(parseBoundReceiptAnchor);
  requireRetarget(
    parsedAnchors.every((anchor): anchor is BoundReceiptAnchor => anchor !== null),
    "Shared rebuild bound fresh runtime store receipt has invalid target anchors",
  );
  const anchors = sortBoundAnchors(parsedAnchors as BoundReceiptAnchor[]);
  const rosterSorted = [...(receipt.roster as string[])].sort();
  const distinctAnchors =
    new Set(anchors.map(anchor => anchor.agentId)).size === anchors.length &&
    new Set(anchors.map(anchor => anchor.storeId)).size === anchors.length &&
    new Set(anchors.map(anchor => anchor.schema)).size === anchors.length;
  requireRetarget(
    distinctAnchors && isDeepStrictEqual(anchors.map(anchor => anchor.agentId), rosterSorted),
    "Shared rebuild bound fresh runtime store anchors do not match receipt roster",
  );
  const parsedSources = (receipt.sourceAnchors as unknown[]).map(parseSourceReceiptAnchor);
  requireRetarget(
    parsedSources.every((anchor): anchor is AgentStoreRecord => anchor !== null),
    "Shared rebuild bound fresh runtime store receipt has invalid source anchors",
  );
  const sourceAnchors = parsedSources as AgentStoreRecord[];
  const sourceSchemas = new Set(sourceAnchors.map(anchor => anchor.schema));
  const sourceStoreIds = new Set(sourceAnchors.map(anchor => anchor.storeId));
  requireRetarget(
    anchors.every(anchor => !sourceSchemas.has(anchor.schema) && !sourceStoreIds.has(anchor.storeId)),
    "Shared rebuild bound fresh runtime store anchors overlap source anchors",
  );
  return { boundAt: receipt.boundAt as number, anchors, sourceAnchors };
}

function readUncommittedFreshStoreReceipt(
  rawReceipt: unknown,
  oldTargetPodUid: string,
): UncommittedFreshStoreReceipt | undefined {
  if (rawReceipt === undefined) return undefined;
  const receipt = recordObject(rawReceipt);
  requireRetarget(receipt !== undefined, "Shared rebuild has a malformed fresh runtime store receipt");
  requireRetarget(
    receipt.podUid === oldTargetPodUid && validClaimStart(receipt.reservedAt),
    "Shared rebuild fresh runtime store receipt does not match its current target",
  );
  if (receipt.roster !== undefined) {
    requireRetarget(
      Array.isArray(receipt.roster) && receipt.roster.every(nonEmptyText),
      "Shared rebuild fresh runtime store receipt has an invalid roster",
    );
  }
  if (receipt.sourceAnchors !== undefined) {
    requireRetarget(
      Array.isArray(receipt.sourceAnchors),
      "Shared rebuild fresh runtime store receipt has invalid source anchors",
    );
  }
  const hasBoundFields =
    receipt.boundAt !== undefined ||
    receipt.anchors !== undefined ||
    receipt.auxiliary !== undefined ||
    receipt.state !== undefined;
  const base: UncommittedFreshStoreReceipt = {
    podUid: receipt.podUid as string,
    reservedAt: receipt.reservedAt as number,
    ...(receipt.roster !== undefined ? { roster: receipt.roster as string[] } : {}),
    ...(receipt.sourceAnchors !== undefined ? { sourceAnchors: receipt.sourceAnchors as unknown[] } : {}),
  };
  return hasBoundFields ? { ...base, bound: readBoundFreshStoreReceipt(receipt) } : base;
}

function readRetargetDispatchedState(
  op: Stored<OperationRecord>,
  scope: ReturnType<typeof readAutomaticSharedSelection>,
  sourcePodUid: string,
  oldTargetPodUid: string,
) {
  const intent = op.restoreAttempt;
  const saved = op.sourceRuntimeRecovery;
  const exclusion = recordObject(saved?.sharedSourceExclusionConfirmed);
  requireRetarget(intent !== undefined && intent.phase === "dispatched", "Shared rebuild retarget requires a dispatched restore attempt");
  const reservedReceipt = readUncommittedFreshStoreReceipt(intent.freshRuntimeStoreReceipt, oldTargetPodUid);
  requireRetarget([
    intent.freshRuntimeStores === true, intent.gatewayId === scope.toGatewayId, intent.fromGatewayId === scope.fromGatewayId,
    intent.uid === scope.uid, intent.slug === scope.slug, intent.operationId === op.id,
    intent.assignmentEpoch === scope.expectedSourceEpoch + 1, isDeepStrictEqual(intent.targetRelease, scope.targetRelease),
    isDeepStrictEqual(intent.plannedSharedRestore, op.input.plannedSharedRestore),
  ].every(Boolean), "Shared rebuild restore attempt does not match its current target");
  requireRetarget(saved !== undefined && exclusion !== undefined && [
    saved.kind === DURABLE_REBUILD, saved.sharedSourceRollback === undefined, saved.sourceEpoch === scope.expectedSourceEpoch,
    matchesHash(saved.expectedSystemConfigCommit, CONFIG_COMMIT), parseWorkspaceCheckpoint(saved.workspaceCommits) !== null,
    validClaimStart(saved.savedAt), validClaimStart(saved.flushStartedAt),
    saved.sharedSourceExclusionStarted !== undefined, isDeepStrictEqual(saved.sharedSourceExclusionStarted, exclusion),
    isDeepStrictEqual(exclusion, intent.sharedSourceExclusion), exclusion.podUid === sourcePodUid,
    Array.isArray(exclusion.excludedAgentIds) && exclusion.excludedAgentIds.length > 0,
  ].every(Boolean), "Shared rebuild requires a confirmed source exclusion matching its dispatched restore");
  return { intent, saved, exclusion, reservedReceipt };
}

function assertRetargetAssignmentsAndTransfer(
  scope: ReturnType<typeof readAutomaticSharedSelection>,
  assignments: readonly Stored<GatewayAssignment>[],
  transfer: ScheduleTransferDoc | null,
  savedAt: unknown,
  oldTargetRuntime: FleetRegistryRecord | null,
) {
  const { op, slug, fromGatewayId, toGatewayId: oldTargetGatewayId, expectedSourceEpoch } = scope;
  const migrationId = `mig-${op.id}`;
  const sourceAssignment = assignments.find(row => row.gatewayId === fromGatewayId);
  const oldTargetAssignment = assignments.find(row => row.gatewayId === oldTargetGatewayId);
  const targetMatches = oldTargetAssignment !== undefined && [
    oldTargetAssignment.state === "migrating", oldTargetAssignment.slug === slug,
    oldTargetAssignment.epoch === expectedSourceEpoch + 1, oldTargetAssignment.updatedByOperationId === op.id,
  ].every(Boolean);
  requireRetarget(assignments.length === 2 && holdsAutomaticSharedSource(sourceAssignment, scope) && targetMatches,
    "Shared rebuild source and current target assignments changed");
  const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
  requireRetarget(transfer !== null && schedule !== null && [
    transfer.migrationId === migrationId, schedule.operationId === migrationId, transfer.slug === slug,
    transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === oldTargetGatewayId,
    transfer.snapshotAt === savedAt, transfer.restoredAt === undefined, transfer.restoredTo === undefined,
  ].every(Boolean), "Shared rebuild schedule transfer is missing, already restored, or mismatched");
  const oldHeartbeat = oldTargetRuntime?.heartbeat;
  const oldTargetClear = oldHeartbeat !== undefined && Array.isArray(oldHeartbeat.mountedCustomers) &&
    !oldHeartbeat.mountedCustomers.includes(slug) && !oldHeartbeat.migratingIn?.includes(slug);
  requireRetarget(oldTargetClear, "current target gateway still mounts or is migrating the tenant");
  return oldTargetAssignment!;
}

function resolveRetargetAgentStoreCustody(
  agentStores: readonly Stored<AgentStoreRecord>[],
  scope: ReturnType<typeof readAutomaticSharedSelection>,
  roster: readonly string[],
  reservedReceipt: UncommittedFreshStoreReceipt | undefined,
): {
  sourceSchemas: string[];
  boundTargetSchemas?: string[];
  restoreSourceAnchorsOnCommit?: AgentStoreRecord[];
} {
  const { fromGatewayId, toGatewayId: oldTargetGatewayId, expectedSourceEpoch } = scope;
  const isUncommittedSourceStoreRow = (row: AgentStoreRecord) =>
    row.gatewayId === fromGatewayId &&
    (row.assignmentEpoch === null || row.assignmentEpoch <= expectedSourceEpoch) &&
    (!(row.kind === "agent" && roster.includes(row.agentId)) ||
      row.assignmentEpoch === null || row.assignmentEpoch === expectedSourceEpoch);
  const currentInventory = agentStores.map(({ revision: _revision, ...record }) => record);
  if (!reservedReceipt?.bound) {
    requireRetarget(
      agentStores.every(isUncommittedSourceStoreRow),
      "Shared rebuild already has agent stores bound outside the source gateway",
    );
    if (reservedReceipt?.sourceAnchors !== undefined) {
      requireRetarget(
        isDeepStrictEqual(currentInventory, reservedReceipt.sourceAnchors),
        "Shared rebuild agent store inventory changed after fresh runtime store reservation",
      );
    }
    return { sourceSchemas: [...new Set(agentStores.map(row => row.schema))].sort() };
  }
  const { boundAt, anchors, sourceAnchors } = reservedReceipt.bound;
  requireRetarget(
    sourceAnchors.every(isUncommittedSourceStoreRow),
    "Shared rebuild bound receipt source anchors do not belong exclusively to the source gateway",
  );
  const storesStillOnSource =
    agentStores.every(isUncommittedSourceStoreRow) &&
    isDeepStrictEqual(currentInventory, sourceAnchors);
  const storesBoundPreCutoverOnOldTarget =
    agentStores.length === anchors.length &&
    agentStores.every(row =>
      row.kind === "agent" &&
      row.gatewayId === oldTargetGatewayId &&
      row.assignmentEpoch === expectedSourceEpoch + 1 &&
      row.recordedAt === boundAt) &&
    isDeepStrictEqual(
      sortBoundAnchors(agentStores.map(row => ({
        agentId: (row as Extract<AgentStoreRecord, { kind: "agent" }>).agentId,
        storeId: row.storeId,
        schema: row.schema,
      }))),
      anchors,
    );
  requireRetarget(
    storesStillOnSource || storesBoundPreCutoverOnOldTarget,
    "Shared rebuild already has agent stores bound outside the source gateway",
  );
  return {
    sourceSchemas: [...new Set(sourceAnchors.map(row => row.schema))].sort(),
    boundTargetSchemas: [...new Set(anchors.map(anchor => anchor.schema))].sort(),
    ...(storesBoundPreCutoverOnOldTarget ? { restoreSourceAnchorsOnCommit: sourceAnchors } : {}),
  };
}

async function readRetargetCurrentCustody(
  tx: PlatformStateTransaction,
  scope: ReturnType<typeof readAutomaticSharedSelection>,
  dispatched: {
    intent: Readonly<Record<string, unknown>>;
    saved: Readonly<Record<string, unknown>>;
    exclusion: Readonly<Record<string, unknown>>;
    reservedReceipt: UncommittedFreshStoreReceipt | undefined;
  },
) {
  const { intent, saved, exclusion, reservedReceipt } = dispatched;
  const { op, uid, slug, fromGatewayId, toGatewayId: oldTargetGatewayId } = scope;
  const [user, assignments, transfer, oldTargetRuntime, activeOps, agentStores] = await Promise.all([
    tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
    tx.users.scheduleTransfers.get(uid, `mig-${op.id}`), tx.fleetRegistry.get(oldTargetGatewayId),
    tx.journal.operations.listForUid(uid, { statuses: ["pending", "running"] }),
    tx.users.agentStores.list(uid),
  ]);
  requireRetarget(user !== null && [
    automaticSharedUserMatches(user, slug, fromGatewayId), user.fences.migration?.operationId === op.id,
    hasOnlyAutomaticSharedSourceFences(user, ["migration", "restoreFence"]),
    await readNativeSchedulerRetirementCustody(tx, user) === "confirmed",
    activeOps.every(candidate => candidate.id === op.id),
  ].every(Boolean), "Shared rebuild owner custody or fences changed");
  const oldRestoreFence = user.fences.restoreFence;
  const { freshRuntimeStoreReceipt: _receipt, ...intentWithoutReceipt } = intent;
  requireRetarget(
    oldRestoreFence !== undefined &&
      (isDeepStrictEqual(oldRestoreFence, intent) || isDeepStrictEqual(oldRestoreFence, intentWithoutReceipt)),
    "Shared rebuild restore fence does not match its dispatched restore attempt",
  );
  let roster: string[];
  try {
    roster = await readSharedRebuildAgentIds(tx, uid, slug);
  } catch {
    throw new SharedRebuildRetargetRefused("Shared rebuild agent roster changed");
  }
  requireRetarget(isDeepStrictEqual(exclusion.excludedAgentIds, roster), "Shared rebuild confirmed source exclusion does not match current agent roster");
  if (reservedReceipt?.roster !== undefined) {
    requireRetarget(isDeepStrictEqual(reservedReceipt.roster, roster), "Shared rebuild fresh runtime store receipt roster changed");
  }
  const storeCustody = resolveRetargetAgentStoreCustody(agentStores, scope, roster, reservedReceipt);
  const oldTargetAssignment = assertRetargetAssignmentsAndTransfer(scope, assignments, transfer, saved.savedAt, oldTargetRuntime);
  return { user, oldRestoreFence, oldTargetAssignment, agentStores, ...storeCustody };
}

function retargetHeartbeatReady(runtime: FleetRegistryRecord, liveRelease: number | null, slug: string, now: number): boolean {
  const { heartbeat } = runtime;
  const lastHeartbeatAt = heartbeat.lastHeartbeatAt;
  return typeof lastHeartbeatAt === "number" && [
    runtime.runtime === "cluster", runtime.release === liveRelease, heartbeat.status === "ready",
    lastHeartbeatAt <= now, lastHeartbeatAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
    !heartbeat.mountedCustomers.includes(slug), !heartbeat.migratingIn?.includes(slug),
  ].every(Boolean);
}

function readRetargetDestinationPod(
  newTargetRoot: GatewayRoot,
  newTargetRuntime: FleetRegistryRecord | null,
  scope: { slug: string; sourcePodUid: string; oldTargetPodUid: string; now: number },
) {
  const { slug, sourcePodUid, oldTargetPodUid, now } = scope;
  const observed = newTargetRuntime?.kubernetes;
  const [pod] = observed?.pods ?? [];
  const writer = newTargetRoot.ephemeralWriter;
  const writerMatches = !writer || (!writer.exclusion && writer.podUid === pod?.uid && writer.podName === pod?.name);
  const ready = newTargetRuntime !== null && observed !== undefined && pod !== undefined && [
    retargetHeartbeatReady(newTargetRuntime, newTargetRoot.liveRelease, slug, now),
    observed.status === "ready", observed.totalPods === 1, observed.readyPods === 1, observed.pods?.length === 1,
    observed.observedAt <= now, observed.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
    nonEmptyText(pod.uid), nonEmptyText(pod.name), pod.uid !== sourcePodUid, pod.uid !== oldTargetPodUid, writerMatches,
  ].every(Boolean);
  requireRetarget(ready, "new target gateway does not have a fresh ready single-pod cluster runtime");
  return { targetPodUid: pod!.uid as string, targetPodName: pod!.name as string, healthyBuild: newTargetRuntime!.openclawHealthyBuild };
}

async function resolveRetargetDestination(tx: PlatformStateTransaction, input: {
  fromGatewayId: string; oldTargetGatewayId: string; toGatewayId: string;
  user: RebuildUser; slug: string; sourcePodUid: string; oldTargetPodUid: string;
  sourceRelease: SharedRebuildRelease; now: number;
}) {
  const { fromGatewayId, oldTargetGatewayId, toGatewayId, user, slug, sourcePodUid, oldTargetPodUid, sourceRelease, now } = input;
  const [sourceRoot, oldTargetRoot, newTargetRoot, newTargetRuntime, newTargetAssignment] = await Promise.all([
    tx.gateways.roots.get(fromGatewayId), tx.gateways.roots.get(oldTargetGatewayId),
    tx.gateways.roots.get(toGatewayId), tx.fleetRegistry.get(toGatewayId),
    tx.gateways.assignments.get(toGatewayId, user.uid),
  ]);
  requireRetarget(newTargetAssignment === null, "new target gateway already has an assignment for this user");
  requireRetarget(sourceRoot !== null && oldTargetRoot !== null && newTargetRoot !== null,
    "source, current target, and new target gateways must all exist");
  requireRetarget([
    newTargetRoot.gatewayClass === "shared", !newTargetRoot.ownerUid, !newTargetRoot.builderSlug,
    newTargetRoot.desiredStatus === "running", !newTargetRoot.retirementClaim, !newTargetRoot.runtimeRestartFence,
    typeof newTargetRoot.liveRelease === "number" && validPositiveInteger(newTargetRoot.liveRelease),
    newTargetRoot.liveRelease === newTargetRoot.desiredRelease,
  ].every(Boolean), "new target gateway is not an active unfenced shared gateway with a converged release");
  const expectedShard = effectiveAgentStoreShardId(sourceRoot.agentStoreShardId);
  requireRetarget([
    effectiveAgentStoreShardId(oldTargetRoot.agentStoreShardId) === expectedShard,
    effectiveAgentStoreShardId(newTargetRoot.agentStoreShardId) === expectedShard,
    effectiveAgentStoreShardId(user.agentStoreShardId) === expectedShard,
  ].every(Boolean), "new target gateway is in a different agent-store cell");
  const { targetPodUid, targetPodName, healthyBuild } = readRetargetDestinationPod(newTargetRoot, newTargetRuntime,
    { slug, sourcePodUid, oldTargetPodUid, now });
  const liveRelease = newTargetRoot.liveRelease as number;
  const artifact = await readGatewayArtifactInStore(tx, toGatewayId, liveRelease);
  requireRetarget(artifact !== null && matchesHash(artifact.openclawSourceSha, SOURCE_SHA) &&
    /@sha256:[a-f0-9]{64}$/.test(artifact.imageTag) && healthyBuild === artifact.openclawSourceSha,
  "new target gateway live release artifact or healthy OpenClaw build cannot be verified");
  const payloadHash = releasePayloadHash(artifact);
  requireRetarget(matchesHash(payloadHash, PAYLOAD_HASH) && payloadHash !== sourceRelease.payloadHash,
    "new target gateway release payload must differ from source release for durable rebuild");
  return {
    agentStoreShardId: expectedShard,
    targetRelease: { release: liveRelease, openclawSourceSha: artifact.openclawSourceSha, payloadHash },
    plannedSharedRestore: { targetPodUid, targetPodName },
  };
}

export async function retargetParkedSharedRebuild(
  tx: PlatformStateTransaction,
  request: RetargetSharedRebuildRequest,
): Promise<SharedRebuildRetargetResult> {
  const { operationId, toGatewayId, now, approval } = request;
  const op = await tx.journal.operations.get(operationId);
  requireRetarget(op !== null, "operation not found", 404);
  const park = assertRetargetOperationHeader(op, operationId);
  const { scope, sourcePodUid, oldTargetPodUid } = readRetargetSelection(op, toGatewayId);
  const dispatched = readRetargetDispatchedState(op, scope, sourcePodUid, oldTargetPodUid);
  const { saved, reservedReceipt } = dispatched;
  const {
    user, oldRestoreFence, oldTargetAssignment, agentStores,
    sourceSchemas, boundTargetSchemas, restoreSourceAnchorsOnCommit,
  } = await readRetargetCurrentCustody(tx, scope, dispatched);
  const { agentStoreShardId, targetRelease, plannedSharedRestore } = await resolveRetargetDestination(tx, {
    fromGatewayId: scope.fromGatewayId, oldTargetGatewayId: scope.toGatewayId, toGatewayId,
    user, slug: scope.slug, sourcePodUid, oldTargetPodUid, sourceRelease: scope.sourceRelease, now,
  });
  const uncommittedFreshStoreCleanup: UncommittedFreshStoreCleanupPlan | undefined = reservedReceipt
    ? {
        oldTargetGatewayId: scope.toGatewayId,
        oldTargetPodUid: reservedReceipt.podUid,
        reservedAt: reservedReceipt.reservedAt,
        ...(reservedReceipt.bound ? { boundAt: reservedReceipt.bound.boundAt } : {}),
        agentStoreShardId,
        sourceSchemas,
        ...(boundTargetSchemas ? { boundTargetSchemas } : {}),
      }
    : undefined;
  const plan: SharedRebuildRetargetPlan = {
    operationId: op.id, uid: scope.uid, slug: scope.slug, fromGatewayId: scope.fromGatewayId,
    oldTargetGatewayId: scope.toGatewayId, toGatewayId, sourceAssignmentEpoch: scope.expectedSourceEpoch,
    targetAssignmentEpoch: scope.expectedSourceEpoch + 1, parkedAt: park.parkedAt,
    oldTargetRelease: scope.targetRelease, targetRelease, plannedSharedRestore,
    ...(uncommittedFreshStoreCleanup ? { uncommittedFreshStoreCleanup } : {}),
  };
  if (!approval) return plan;
  requireRetarget(approval.expectedParkedAt === park.parkedAt && Boolean(approval.actor.trim()) &&
    Boolean(approval.reason.trim()) && Boolean(approval.auditId),
  "Shared rebuild retarget approval is stale or incomplete");
  if (uncommittedFreshStoreCleanup) {
    requireRetarget(
      approval.uncommittedFreshStoreCleanup !== undefined,
      "Shared rebuild uncommitted fresh runtime stores must be cleaned up before retargeting",
    );
  }
  const { targetPreflight: _clearedPreflight, targetSchedulerMigrationId: _clearedScheduler, ...nextRecovery } = saved;
  const nextInput = {
    ...op.input,
    toGatewayId,
    targetRelease,
    plannedSharedRestore,
    retargetedFrom: {
      toGatewayId: scope.toGatewayId,
      targetRelease: scope.targetRelease,
      plannedSharedRestore: op.input.plannedSharedRestore,
      auditId: approval.auditId,
      at: now,
      ...(approval.uncommittedFreshStoreCleanup
        ? { uncommittedFreshStoreCleanup: approval.uncommittedFreshStoreCleanup }
        : {}),
    },
  };
  const resumed = await resumeParkedOperationInTransaction(tx, {
    operationId: op.id, parkedAt: park.parkedAt, actor: approval.actor,
    reason: approval.reason, auditId: approval.auditId, now,
  });
  await tx.gateways.assignments.delete(scope.toGatewayId, scope.uid, {
    revision: oldTargetAssignment.revision,
    epoch: scope.expectedSourceEpoch + 1,
    state: ["migrating"],
  });
  if (restoreSourceAnchorsOnCommit) {
    for (const row of agentStores) {
      await tx.users.agentStores.delete(scope.uid, agentStoreRecordKey(row));
    }
    for (const sourceRow of restoreSourceAnchorsOnCommit) {
      await tx.users.agentStores.put(scope.uid, sourceRow);
    }
  }
  await tx.users.records.setFence(scope.uid, "restoreFence", { clear: true }, oldRestoreFence);
  await tx.users.scheduleTransfers.patch(scope.uid, `mig-${op.id}`, { targetGatewayId: toGatewayId });
  await tx.journal.operations.patch(op.id, {
    gatewayId: toGatewayId,
    input: nextInput,
    restoreAttempt: { clear: true },
    schedulerHandoff: { clear: true },
    sourceRuntimeRecovery: nextRecovery,
    lastProgressAt: now,
  }, { status: ["pending"], startedAt: null });
  return {
    ...plan,
    auditId: approval.auditId,
    park: resumed,
    ...(approval.uncommittedFreshStoreCleanup
      ? { uncommittedFreshStoreCleanupResult: approval.uncommittedFreshStoreCleanup }
      : {}),
  };
}

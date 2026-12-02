import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import type { NativeScheduleCheckpoint, RuntimeConfigRestoreOmission } from "@octogee/shared/types/fleet-controller";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { resolveUserGatewayControlState } from "@octogee/shared/types/glm";
import { parseAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { requireClientPlacementOwner } from "./placement-automation-owner.js";
import { markAssignmentStateInTransaction } from "./fleet-state.js";
import { readDurableRebuildCandidateHome, readDurableRebuildHomeDisk } from "./durable-rebuild-home.js";
export { durableRebuildCandidateRuntime, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import { readGatewayArtifactInStore } from "./gateway-live-release.js";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
import type {
  FleetRegistryRecord, GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction,
} from "./platform-state/index.js";

const CLEAR = { clear: true } as const;
const CONFIG_COMMIT = /^[a-f0-9]{40}$/;
const SOURCE_SHA = /^[a-f0-9]{40}$/;
const PAYLOAD_HASH = /^[a-f0-9]{64}$/;

export class DurableRebuildApprovalChangedError extends Error {
  override name = "DurableRebuildApprovalChangedError";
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

export async function readSharedRebuildAgentIds(state: Pick<PlatformStateStore, "users">, uid: string, slug: string): Promise<string[]> {
  const [user, stores] = await Promise.all([state.users.records.get(uid), state.users.agentStores.list(uid)]);
  if (user?.slug !== slug) throw new Error("durable rebuild Shared agent owner changed");
  const ids = [...new Set([workspaceDefaultAgentId(slug), ...(user.openclaw.agentId ? [user.openclaw.agentId] : []),
    ...user.agents.agentIds, ...stores.flatMap(store => store.kind === "agent" ? [store.agentId] : [])])].sort();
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
  const compare = (left: string, right: string) => left < right ? -1 : left > right ? 1 : 0;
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
  kind: "durable-rebuild";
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
}

export function normalizeDurableConfigOmissions(value: unknown): RuntimeConfigRestoreOmission[] | null {
  if (!Array.isArray(value) || value.some(entry => !entry || typeof entry.path !== "string" ||
      !entry.path || entry.path.length > 1_024 || entry.reason !== "target_rejected")) return null;
  const normalized = value.map(({ path, reason }) => ({ path, reason })).sort((left, right) =>
    left.path < right.path ? -1 : left.path > right.path ? 1 : 0);
  return new Set(normalized.map(entry => entry.path)).size === normalized.length ? normalized : null;
}

export function readDurableRebuildRequest(op: Pick<OperationRecord, "id" | "startedAt" | "input">): DurableRebuildRequest {
  const { uid, userSlug: slug, fromGatewayId, toGatewayId, expectedSourceEpoch, targetRelease,
    sourceInstanceId, sourcePodUid, targetInstanceId } = op.input;
  const wakeLease = op.input.wakeLease as DurableRebuildRequest["wakeLease"];
  const release = targetRelease as DurableRebuildRequest["targetRelease"] | undefined;
  const approval = op.input.approvedDurableInputs as Record<string, unknown> | undefined;
  const { configRevision: approvedConfigRevision, workspaceCheckpoint: approvedWorkspaceCheckpoint,
    scheduleCheckpoint: approvedScheduleCheckpoint } = approval ?? {};
  const approvedConfigOmissions = normalizeDurableConfigOmissions(approval?.configOmissions);
  const held = approval?.heldScheduleIds;
  const approvedHeldScheduleIds = Array.isArray(held) && held.every(id => typeof id === "string" && id.length > 0) &&
    new Set(held).size === held.length ? [...held].sort() : null;
  const vmSource = typeof sourceInstanceId === "string" && /^\d+$/.test(sourceInstanceId) && sourcePodUid === undefined;
  const sharedSource = typeof sourcePodUid === "string" && /^[a-z0-9-]{1,128}$/i.test(sourcePodUid) && sourceInstanceId === undefined;
  if (op.input.durableRebuild !== true || typeof uid !== "string" || !uid || typeof slug !== "string" || !slug ||
      typeof fromGatewayId !== "string" || typeof toGatewayId !== "string" || fromGatewayId === toGatewayId ||
      typeof expectedSourceEpoch !== "number" || !Number.isSafeInteger(expectedSourceEpoch) || expectedSourceEpoch < 0 ||
      !release || !Number.isSafeInteger(release.release) || release.release < 1 ||
      !SOURCE_SHA.test(release.openclawSourceSha) || !PAYLOAD_HASH.test(release.payloadHash) ||
      typeof approvedConfigRevision !== "string" || !CONFIG_COMMIT.test(approvedConfigRevision) ||
      typeof approvedWorkspaceCheckpoint !== "string" || !PAYLOAD_HASH.test(approvedWorkspaceCheckpoint) ||
      typeof approvedScheduleCheckpoint !== "string" || !PAYLOAD_HASH.test(approvedScheduleCheckpoint) ||
      (wakeLease !== undefined && (!sharedSource || typeof wakeLease?.leaseId !== "string" || !wakeLease.leaseId ||
        !Number.isSafeInteger(wakeLease.generation) || wakeLease.generation < 1)) ||
      !approvedConfigOmissions || !approvedHeldScheduleIds || (!vmSource && !sharedSource) ||
      typeof targetInstanceId !== "string" || !/^\d+$/.test(targetInstanceId) || sourceInstanceId === targetInstanceId ||
      typeof op.startedAt !== "number" || !Number.isSafeInteger(op.startedAt) || op.startedAt <= 0) {
    throw new Error("durable rebuild operation has no exact placement and release scope");
  }
  return { operationId: op.id, claimStartedAt: op.startedAt, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch,
    approvedConfigRevision, approvedWorkspaceCheckpoint, approvedScheduleCheckpoint, approvedConfigOmissions, approvedHeldScheduleIds,
    ...(vmSource ? { sourceInstanceId } : { sourcePodUid: sourcePodUid as string }), ...(wakeLease ? { wakeLease } : {}), targetInstanceId,
    targetRelease: { release: release.release, openclawSourceSha: release.openclawSourceSha, payloadHash: release.payloadHash } };
}

function scopedVm(runtime: FleetRegistryRecord | null): DurableRebuildVm | null {
  if (runtime?.runtime !== "gce-vm" || !runtime.vm?.instanceId) return null;
  return { name: runtime.vm.instanceName, zone: runtime.vm.zone, instanceId: runtime.vm.instanceId };
}

function ownsGateway(root: GatewayRoot | null, input: DurableRebuildRequest): root is GatewayRoot {
  return root?.ownerUid === input.uid && root.builderSlug === input.slug && root.gatewayClass === "isolated" &&
    !root.runtimeRestartFence && !root.retirementClaim;
}

function savedRebuild(op: OperationRecord): SavedRebuild | null {
  const value = op.sourceRuntimeRecovery as Partial<SavedRebuild> | undefined;
  if (value?.kind !== "durable-rebuild" || !value.source || !value.target || !value.workspaceCommits ||
      !value.expectedSystemConfigCommit || !CONFIG_COMMIT.test(value.expectedSystemConfigCommit) ||
      !value.savedAt || !readDisks(value.disks)) return null;
  return value as SavedRebuild;
}

async function readRebuild(tx: PlatformStateTransaction, input: DurableRebuildRequest) {
  const { uid, operationId, fromGatewayId, toGatewayId, targetRelease } = input;
  const [op, user, source, target, sourceRuntime, targetRuntime, sourceAssignment, targetAssignments, targetArtifact, transfer] =
    await Promise.all([
      tx.journal.operations.get(operationId), tx.users.records.get(uid),
      tx.gateways.roots.get(fromGatewayId), tx.gateways.roots.get(toGatewayId),
      tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(toGatewayId),
      tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.list(toGatewayId),
      readGatewayArtifactInStore(tx, toGatewayId, targetRelease.release), tx.users.scheduleTransfers.get(uid, `mig-${operationId}`),
    ]);
  if (!op || op.status !== "running" || op.kind !== "migrate-user" || op.origin !== (input.wakeLease ? "automatic" : "operator") ||
      op.input.source !== "operator-durable-rebuild" ||
      !isDeepStrictEqual(readDurableRebuildRequest(op), input) || !user || user.slug !== input.slug ||
      user.openclaw.status !== "complete" || user.openclaw.managedBy === "operator" ||
      !accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }) ||
      !source || source.runtimeRestartFence || source.retirementClaim ||
      (!input.sourcePodUid ? !ownsGateway(source, input) : source.gatewayClass !== "shared") ||
      !ownsGateway(target, input) || target.desiredStatus !== "running" ||
      target.liveRelease !== targetRelease.release || target.desiredRelease !== targetRelease.release ||
      targetRuntime?.release !== targetRelease.release || targetRuntime.lifecycle !== "serving" ||
      !targetArtifact || targetArtifact.openclawSourceSha !== targetRelease.openclawSourceSha ||
      releasePayloadHash(targetArtifact) !== targetRelease.payloadHash) {
    throw new Error("durable rebuild ownership, operation claim, or target release changed");
  }
  if (input.wakeLease && !savedRebuild(op) && op.cutoverCommittedAt === undefined) await requireClientPlacementOwner(tx);
  const sourceVm = scopedVm(sourceRuntime);
  const observed = sourceRuntime?.kubernetes;
  const sharedSourceVerified = sourceRuntime?.runtime === "cluster" && observed?.totalPods === 1 &&
    observed.readyPods === 1 && observed.pods?.length === 1 && observed.pods[0].uid === input.sourcePodUid;
  const sourceWriter = input.sourcePodUid
    ? sharedSourceVerified || op.cutoverCommittedAt !== undefined ? { podUid: input.sourcePodUid } : null
    : sourceVm?.instanceId === input.sourceInstanceId ? sourceVm : null;
  const targetVm = scopedVm(targetRuntime);
  if (!sourceWriter || targetVm?.instanceId !== input.targetInstanceId ||
      targetRuntime.vm?.status !== "RUNNING") {
    throw new Error("durable rebuild requires distinct owned virtual machines");
  }
  const saved = savedRebuild(op);
  const candidateHome = readDurableRebuildCandidateHome(targetRuntime);
  const sourceHome = readDurableRebuildHomeDisk(user.home.homeDisk);
  if (!candidateHome?.home || candidateHome.uid !== uid || candidateHome.instanceId !== input.targetInstanceId ||
      candidateHome.sourceGatewayId !== fromGatewayId || candidateHome.sourceAssignmentEpoch !== input.expectedSourceEpoch ||
      !isDeepStrictEqual(candidateHome.targetRelease, input.targetRelease) ||
      (candidateHome.phase === "preparing" && (input.sourcePodUid ? !!sourceHome || !!user.home.computer : !sourceHome || candidateHome.home.id === sourceHome.id)) ||
      (candidateHome.phase === "promoted" && (op.restoreAttempt?.phase !== "acknowledged" ||
        candidateHome.home.id !== sourceHome?.id))) {
    throw new Error("durable rebuild has no distinct candidate home custody");
  }
  if (saved && (!isDeepStrictEqual(saved.source, sourceWriter) || !isDeepStrictEqual(saved.target, targetVm))) {
    throw new Error("durable rebuild saved virtual machine identity changed");
  }
  return { op, user, source, target, sourceAssignment, targetAssignments, saved, transfer, sourceWriter, targetVm,
    targetRuntime, candidateHome, sourceHome };
}

type RebuildState = Awaited<ReturnType<typeof readRebuild>>;

function requireSourcePlacement(state: RebuildState, input: DurableRebuildRequest, allowCancelled = false) {
  const { op, user, sourceAssignment, targetAssignments, saved, source, targetRuntime } = state;
  const expectedState = saved ? "quiescing" : sourceAssignment?.state;
  const fenceNames = unsettledUserFences(user.fences);
  const process = targetRuntime.heartbeat.openclawProcess;
  const targetHeld = (process?.state === "held" && process.migrationId === null) ||
    ((process?.state === "held" || process?.state === "hydrated") && process.migrationId === `mig-${input.operationId}`);
  const ownQuiesce = sourceAssignment?.state === "quiescing" && sourceAssignment.updatedByOperationId === input.operationId &&
    user.fences.migration?.operationId === input.operationId;
  if (user.gateway?.gatewayId !== input.fromGatewayId || sourceAssignment?.epoch !== input.expectedSourceEpoch ||
      sourceAssignment.slug !== input.slug || targetAssignments.length || sourceAssignment.state !== expectedState ||
      (sourceAssignment.state !== "serving" && !ownQuiesce) ||
      fenceNames.some(name => name !== "migration" && (name !== "computerRecovery" || !saved ||
        user.fences.computerRecovery?.operationId !== input.operationId)) ||
      (user.fences.migration && !ownQuiesce) ||
      source.desiredStatus !== (saved && !input.sourcePodUid ? "paused" : "running") || (!allowCancelled && !saved && op.cancellationRequestedAt !== undefined) ||
      !targetHeld) {
    throw new Error("durable rebuild source placement changed");
  }
  const lease = user.activationLease;
  const validLease = !lease || (input.sourcePodUid
    ? (lease.status === "parked" || lease.status === "requested" ||
        lease.status === "provisioning" && lease.targetGatewayId === input.toGatewayId)
    : lease.status === "active" && lease.targetGatewayId === input.fromGatewayId);
  if (!validLease || input.wakeLease && (lease?.leaseId !== input.wakeLease.leaseId ||
      lease.generation !== input.wakeLease.generation || lease.status !== "requested")) {
    throw new Error("durable rebuild source activation ownership changed");
  }
  return sourceAssignment;
}

export async function readDurableRebuildProgress(store: PlatformStateStore, input: DurableRebuildRequest, allowCancelled = false) {
  return store.transaction({ label: "durable-rebuild.read-progress", readOnly: true }, async tx => {
    const state = await readRebuild(tx, input);
    if (state.op.cutoverCommittedAt === undefined) requireSourcePlacement(state, input, allowCancelled);
    const { saved, sourceWriter, targetVm, op } = state;
    return { saved: saved !== null, committed: op.cutoverCommittedAt !== undefined, disks: saved?.disks,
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
    const state = await readRebuild(tx, input);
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
    const state = await readRebuild(tx, input);
    const { source, user, sourceWriter, targetVm, sourceAssignment, candidateHome, sourceHome } = state;
    requireSourcePlacement(state, input);
    if (state.saved) return;
    const workspace = user.workspaceCheckpoint;
    const commits = parseWorkspaceCheckpoint(workspace?.commits);
    const schedule = parseScheduleCheckpoint(checkpoint.scheduleSnapshot);
    const migrationId = `mig-${input.operationId}`;
    const disks = readDisks(checkpoint.disks);
    if (!disks || disks.sourceHomeDiskId !== sourceHome?.id || disks.targetHomeDiskId !== candidateHome.home?.id ||
        !isDeepStrictEqual(checkpoint.writers, { source: sourceWriter, target: targetVm }) || sourceAssignment?.state !== "quiescing" ||
        !workspace || !commits ||
        workspace.gatewayId !== input.fromGatewayId || workspace.assignmentEpoch !== input.expectedSourceEpoch ||
        workspace.observedAt < checkpoint.flushStartedAt || workspace.observedAt > now + 5_000 ||
        !schedule || schedule.operationId !== migrationId || schedule.agentIds.some(id => {
          const agent = parseAgentId(id);
          return agent.kind === "unknown" || agent.username !== input.slug;
        }) ||
        schedule.jobs.some(job => !schedule.agentIds.includes(job.agentId))) {
      throw new Error("durable rebuild requires same-epoch Git, config and scheduler receipts");
    }
    if (checkpoint.systemConfigCommit !== input.approvedConfigRevision ||
        durableWorkspaceApprovalHash(commits) !== input.approvedWorkspaceCheckpoint ||
        durableScheduleApprovalHash(schedule) !== input.approvedScheduleCheckpoint) {
      throw new DurableRebuildApprovalChangedError("durable rebuild source data changed since preview");
    }
    const saved = {
      kind: "durable-rebuild", expectedSystemConfigCommit: checkpoint.systemConfigCommit,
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

export async function commitDurableRebuild(
  store: PlatformStateStore,
  input: DurableRebuildRequest,
  excludedSource: DurableRebuildExcludedSource,
  now: number,
): Promise<DurableRebuildRestore> {
  return store.transaction({ label: "durable-rebuild.commit" }, async tx => {
    const state = await readRebuild(tx, input);
    const { op, saved, transfer, targetAssignments, user, source, target, candidateHome, sourceHome } = state;
    const targetEpoch = input.expectedSourceEpoch + 1;
    const intent = op.restoreAttempt;
    const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
    const sourceIdentity = "podUid" in excludedSource ? { podUid: excludedSource.podUid } : excludedSource;
    if (!saved || !schedule || !isDeepStrictEqual(saved.source, sourceIdentity) ||
        ("instanceId" in excludedSource && (source.desiredStatus !== "paused" || source.updatedBy !== input.operationId)) ||
        schedule.operationId !== `mig-${op.id}` ||
        transfer?.targetGatewayId !== input.toGatewayId || transfer.sourceGatewayId !== input.fromGatewayId) {
      throw new Error("durable rebuild has no saved and excluded source");
    }
    const restore = { targetEpoch, expectedSystemConfigCommit: saved.expectedSystemConfigCommit, workspaceCommits: saved.workspaceCommits, schedule };
    if (op.cutoverCommittedAt !== undefined) {
      const [assignment] = targetAssignments;
      if (user.gateway?.gatewayId !== input.toGatewayId || targetAssignments.length !== 1 ||
          assignment?.uid !== input.uid || assignment.epoch !== targetEpoch || assignment.updatedByOperationId !== input.operationId ||
          !intent || intent.freshRuntimeStores !== true || !isDeepStrictEqual(intent.targetRelease, input.targetRelease) ||
          ("podUid" in excludedSource && !isDeepStrictEqual(intent.sharedSourceExclusion, excludedSource)) ||
          (intent.phase !== "dispatched" && intent.phase !== "acknowledged")) throw new Error("durable rebuild restore ownership changed");
      return { ...restore, restorePending: intent.phase === "dispatched" };
    }
    const sourceAssignment = requireSourcePlacement(state, input);
    const { uid, slug, toGatewayId, fromGatewayId, operationId, claimStartedAt } = input;
    const fence = user.fences.computerRecovery;
    if ("instanceId" in excludedSource && (!fence || fence.instanceId !== excludedSource.instanceId || fence.gatewayId !== fromGatewayId ||
        fence.assignmentEpoch !== input.expectedSourceEpoch)) throw new Error("durable rebuild source exclusion fence changed");
    if ("podUid" in excludedSource && !isDeepStrictEqual(excludedSource.excludedAgentIds, await readSharedRebuildAgentIds(tx, uid, slug))) {
      throw new Error("durable rebuild Shared source unmount did not cover its exact agent roster");
    }
    const handoff = { uid, slug, migrationId: `mig-${op.id}`, fromGatewayId, toGatewayId, stageAfterCutover: true as const };
    const dispatch = {
      uid, slug, gatewayId: toGatewayId, fromGatewayId, assignmentEpoch: targetEpoch, operationId, claimStartedAt,
      attemptId: `${operationId}-${claimStartedAt}`, dispatchClaimStartedAt: claimStartedAt, phase: "dispatched",
      dispatchedAt: now, targetRelease: input.targetRelease, expectedSystemConfigCommit: saved.expectedSystemConfigCommit,
      workspaceCommits: saved.workspaceCommits, freshRuntimeStores: true,
      ...("podUid" in excludedSource ? { sharedSourceExclusion: excludedSource } : {}),
      durableRebuildHomePromotion: { sourceHome, targetHome: candidateHome.home,
        ...(input.sourceInstanceId ? { sourceInstanceId: input.sourceInstanceId } : { sourcePodUid: input.sourcePodUid }),
        targetInstanceId: input.targetInstanceId },
    };
    const control = resolveUserGatewayControlState({ ...target, builderAccess: target.builderAccess ?? undefined }, uid);
    await tx.gateways.assignments.put({
      gatewayId: toGatewayId, uid, slug, state: "serving", source: "migrate-user",
      epoch: targetEpoch, createdAt: now, updatedAt: now, updatedByOperationId: operationId,
    });
    await tx.gateways.assignments.delete(fromGatewayId, uid, { epoch: sourceAssignment.epoch });
    await tx.users.records.setGatewayMirror(uid, {
      gatewayId: toGatewayId, gatewayAssignedAt: now, gatewayProfile: control.gatewayProfile, controlUiEnabled: control.controlUiEnabled,
    }, { gatewayId: fromGatewayId, revision: user.revision });
    if (user.fences.migration) await tx.users.records.setFence(uid, "migration", CLEAR, user.fences.migration);
    await tx.users.records.setFence(uid, "restoreFence", dispatch, "absent");
    if (user.activationLease) {
      const { leaseId, generation, status } = user.activationLease;
      await tx.users.records.patchActivationLease(uid, { targetGatewayId: toGatewayId,
        ...(input.sourcePodUid ? { status: "active" as const } : {}) }, { leaseId, generation, status: [status] });
      if (target.allocation?.claimedByUid === uid) {
        await tx.gateways.roots.patch(toGatewayId, { allocation: { ...target.allocation, leaseId, generation }, updatedAt: now },
          { revision: target.revision });
      }
    }
    await tx.journal.operations.patch(operationId, {
      cutoverCommittedAt: now, restoreAttempt: dispatch, schedulerHandoff: handoff, lastProgressAt: now,
    }, { status: ["running"], startedAt: claimStartedAt });
    return { ...restore, restorePending: true };
  });
}

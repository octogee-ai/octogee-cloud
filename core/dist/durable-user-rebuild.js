export { builderHasActiveEnvironmentRollout, builderHasDurableReleaseSelection, builderHasPreparedRebuildDestination } from "./environment-builder-rollout.js";
import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { parseAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { requireClientPlacementOwner } from "./placement-automation-owner.js";
import { CONTINUOUS_PLACEMENT_SOURCE, PLACEMENT_MIGRATION_ACTOR, continuousPlacementMigrationOperationId, readNativeSchedulerRetirementCustody } from "./placement-migrations.js";
import { markAssignmentStateInTransaction, resumedRestoreIntent } from "./fleet-state.js";
import { durableRebuildAllowsSourceHome, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk } from "./durable-rebuild-home.js";
export { durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableRebuildPreparationExpired, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import { readGatewayArtifactInStore } from "./gateway-live-release.js";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
const CONFIG_COMMIT = /^[a-f0-9]{40}$/;
const SOURCE_SHA = /^[a-f0-9]{40}$/;
const PAYLOAD_HASH = /^[a-f0-9]{64}$/;
const DURABLE_REBUILD = "durable-rebuild";
const MIGRATE_USER = "migrate-user";
export class DurableRebuildApprovalChangedError extends Error {
    name = "DurableRebuildApprovalChangedError";
}
export class SharedRetirementJournalMissingError extends Error {
    name = "SharedRetirementJournalMissingError";
}
export const SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID = "octogee-unmatched-route";
export async function readSharedRebuildAgentIds(state, uid, slug) {
    const [user, stores] = await Promise.all([state.users.records.get(uid), state.users.agentStores.list(uid)]);
    if (user?.slug !== slug)
        throw new Error("durable rebuild Shared agent owner changed");
    const ids = [...new Set([workspaceDefaultAgentId(slug), ...(user.openclaw.agentId ? [user.openclaw.agentId] : []),
            ...user.agents.agentIds, ...stores.flatMap(store => store.kind === "agent" && store.agentId !== SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID ? [store.agentId] : [])])].sort();
    if (ids.length > 512 || ids.some(id => {
        const agent = parseAgentId(id);
        return agent.kind === "unknown" || agent.username !== slug;
    }))
        throw new Error("durable rebuild Shared agent roster is incomplete or foreign");
    return ids;
}
function canonical(value) {
    if (Array.isArray(value))
        return value.map(canonical);
    if (value && typeof value === "object") {
        return Object.fromEntries(Object.keys(value).sort().map(key => [key, canonical(value[key])]));
    }
    return value;
}
function checkpointHash(value) {
    return createHash("sha256").update(JSON.stringify(canonical(value))).digest("hex");
}
export function durableWorkspaceApprovalHash(commits) {
    return checkpointHash(commits);
}
export function durableScheduleApprovalHash(snapshot) {
    function compare(left, right) {
        if (left === right)
            return 0;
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
function readDisks(value) {
    if (!value)
        return null;
    const { sourceHomeDiskId, sourceBootDiskId, targetHomeDiskId, targetBootDiskId } = value;
    const ids = sourceHomeDiskId === undefined && sourceBootDiskId === undefined
        ? [targetHomeDiskId, targetBootDiskId] : [sourceHomeDiskId, sourceBootDiskId, targetHomeDiskId, targetBootDiskId];
    return ids.every(id => typeof id === "string" && /^\d+$/.test(id)) && new Set(ids).size === ids.length ? value : null;
}
export function normalizeDurableConfigOmissions(value) {
    if (!Array.isArray(value) || value.some(entry => !entry || typeof entry.path !== "string" ||
        !entry.path || entry.path.length > 1_024 || entry.reason !== "target_rejected"))
        return null;
    const normalized = value.map(({ path, reason }) => ({ path, reason })).sort((left, right) => {
        if (left.path === right.path)
            return 0;
        return left.path < right.path ? -1 : 1;
    });
    return new Set(normalized.map(entry => entry.path)).size === normalized.length ? normalized : null;
}
export function readDurableRebuildRequest(op) {
    const { uid, userSlug: slug, fromGatewayId, toGatewayId, expectedSourceEpoch, targetRelease, sourceInstanceId, sourcePodUid, targetInstanceId } = op.input;
    const release = targetRelease;
    const wakeLease = op.input.wakeLease;
    const approval = readRebuildApproval(op.input.approvedDurableInputs);
    const source = requestSource({ sourceInstanceId, sourcePodUid, targetInstanceId, wakeLease });
    if (op.input.durableRebuild !== true || typeof uid !== "string" || !uid || typeof slug !== "string" || !slug ||
        typeof fromGatewayId !== "string" || typeof toGatewayId !== "string" || fromGatewayId === toGatewayId ||
        typeof expectedSourceEpoch !== "number" || !validEpoch(expectedSourceEpoch) ||
        !validClaimStart(op.startedAt) || !source)
        throw invalidRequest();
    if (!validRelease(release) || !approval)
        throw invalidRequest();
    return { operationId: op.id, claimStartedAt: op.startedAt, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch,
        ...approval, ...source,
        targetRelease: { release: release.release, openclawSourceSha: release.openclawSourceSha, payloadHash: release.payloadHash } };
}
function readRebuildApproval(value) {
    const approval = value;
    const { configRevision: approvedConfigRevision, workspaceCheckpoint: approvedWorkspaceCheckpoint, scheduleCheckpoint: approvedScheduleCheckpoint } = approval ?? {};
    const approvedConfigOmissions = normalizeDurableConfigOmissions(approval?.configOmissions);
    const held = approval?.heldScheduleIds;
    const approvedHeldScheduleIds = Array.isArray(held) && held.every(id => typeof id === "string" && id.length > 0) &&
        new Set(held).size === held.length ? [...held].sort() : null;
    if (!approvedConfigOmissions || !approvedHeldScheduleIds ||
        !matchesHash(approvedConfigRevision, CONFIG_COMMIT) ||
        !matchesHash(approvedWorkspaceCheckpoint, PAYLOAD_HASH) ||
        !matchesHash(approvedScheduleCheckpoint, PAYLOAD_HASH))
        return null;
    return { approvedConfigRevision, approvedWorkspaceCheckpoint, approvedScheduleCheckpoint, approvedConfigOmissions, approvedHeldScheduleIds };
}
function invalidRequest() {
    return new Error("durable rebuild operation has no exact placement and release scope");
}
function validClaimStart(value) {
    return typeof value === "number" && validPositiveInteger(value);
}
function validEpoch(value) {
    return Number.isSafeInteger(value) && value >= 0;
}
function validPositiveInteger(value) {
    return Number.isSafeInteger(value) && value > 0;
}
function matchesHash(value, pattern) {
    return typeof value === "string" && pattern.test(value);
}
function validRelease(value) {
    return !!value && validPositiveInteger(value.release) && matchesHash(value.openclawSourceSha, SOURCE_SHA) && matchesHash(value.payloadHash, PAYLOAD_HASH);
}
function requestSource({ sourceInstanceId, sourcePodUid, targetInstanceId, wakeLease }) {
    if (!matchesHash(targetInstanceId, /^\d+$/) || targetInstanceId === sourceInstanceId)
        return null;
    if (sourcePodUid === undefined && matchesHash(sourceInstanceId, /^\d+$/) && wakeLease === undefined) {
        return { sourceInstanceId, targetInstanceId };
    }
    if (sourceInstanceId !== undefined || !matchesHash(sourcePodUid, /^[a-z0-9-]{1,128}$/i))
        return null;
    if (wakeLease === undefined)
        return { sourcePodUid, targetInstanceId };
    if (typeof wakeLease?.leaseId !== "string" || !wakeLease.leaseId || !validPositiveInteger(wakeLease.generation))
        return null;
    return { sourcePodUid, targetInstanceId, wakeLease };
}
function scopedVm(runtime) {
    if (runtime?.runtime !== "gce-vm" || !runtime.vm?.instanceId)
        return null;
    return { name: runtime.vm.instanceName, zone: runtime.vm.zone, instanceId: runtime.vm.instanceId };
}
function ownsGateway(root, input) {
    return root?.ownerUid === input.uid && root.builderSlug === input.slug && root.gatewayClass === "isolated" &&
        !root.runtimeRestartFence && !root.retirementClaim;
}
function savedRebuild(op) {
    const value = op.sourceRuntimeRecovery;
    if (value?.kind !== DURABLE_REBUILD || !value.source || !value.target || !value.workspaceCommits ||
        !value.expectedSystemConfigCommit || !CONFIG_COMMIT.test(value.expectedSystemConfigCommit) ||
        !value.savedAt || !readDisks(value.disks))
        return null;
    return value;
}
async function readRebuild(tx, input, status) {
    const { uid, operationId, fromGatewayId, toGatewayId, targetRelease } = input;
    const [op, user, source, target, sourceRuntime, targetRuntime, sourceAssignment, targetAssignments, targetArtifact, transfer] = await Promise.all([
        tx.journal.operations.get(operationId), tx.users.records.get(uid),
        tx.gateways.roots.get(fromGatewayId), tx.gateways.roots.get(toGatewayId),
        tx.fleetRegistry.get(fromGatewayId), tx.fleetRegistry.get(toGatewayId),
        tx.gateways.assignments.get(fromGatewayId, uid), tx.gateways.assignments.list(toGatewayId),
        readGatewayArtifactInStore(tx, toGatewayId, targetRelease.release), tx.users.scheduleTransfers.get(uid, `mig-${operationId}`),
    ]);
    if (!op || !user || !source || !target || !targetRuntime)
        throw rebuildOwnershipChanged();
    if (![validOperationOwner(op, user, input, status), sourceRootMatches(source, input),
        targetReleaseMatches(target, targetRuntime, targetArtifact, input)].every(Boolean))
        throw rebuildOwnershipChanged();
    const saved = savedRebuild(op);
    if (input.wakeLease && !saved && op.cutoverCommittedAt === undefined)
        await requireClientPlacementOwner(tx);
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
function requireRebuildWriters(input, { sourceRuntime, targetRuntime, op, saved }) {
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
function rebuildOwnershipChanged() {
    return new Error("durable rebuild ownership, operation claim, or target release changed");
}
function durableRebuildClaimStartedAt(op, status) {
    return status === "running" ? op.startedAt : op.attemptHistory?.at(-1)?.startedAt ?? null;
}
function validOperationOwner(op, user, input, status) {
    return [
        op.status === status, op.kind === MIGRATE_USER, op.origin === (input.wakeLease ? "automatic" : "operator"),
        op.input.source === "operator-durable-rebuild",
        isDeepStrictEqual(readDurableRebuildRequest({ ...op, startedAt: durableRebuildClaimStartedAt(op, status) }), input),
        user.slug === input.slug, user.openclaw.status === "complete", user.openclaw.managedBy !== "operator",
        accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }),
    ].every(Boolean);
}
function sourceRootMatches(source, input) {
    return !source.runtimeRestartFence && !source.retirementClaim &&
        (input.sourcePodUid ? source.gatewayClass === "shared" : ownsGateway(source, input));
}
function targetReleaseMatches(target, runtime, artifact, input) {
    const { targetRelease } = input;
    return ownsGateway(target, input) && target.desiredStatus === "running" &&
        target.liveRelease === targetRelease.release && target.desiredRelease === targetRelease.release &&
        runtime?.release === targetRelease.release && ["provisioning", "serving"].includes(runtime.lifecycle) &&
        !!artifact && artifact.openclawSourceSha === targetRelease.openclawSourceSha && releasePayloadHash(artifact) === targetRelease.payloadHash;
}
function readSourceWriter(runtime, input, op) {
    if (!input.sourcePodUid) {
        const vm = scopedVm(runtime);
        return vm?.instanceId === input.sourceInstanceId ? vm : null;
    }
    if (op.restoreAttempt?.phase === "dispatched" || op.cutoverCommittedAt !== undefined || sharedWriterCurrent(runtime, input.sourcePodUid)) {
        return { podUid: input.sourcePodUid };
    }
    return null;
}
function sharedWriterCurrent(runtime, podUid) {
    const observed = runtime?.kubernetes;
    return runtime?.runtime === "cluster" && observed?.totalPods === 1 && observed.readyPods === 1 &&
        observed.pods?.length === 1 && observed.pods[0].uid === podUid;
}
function candidateUsesFreshHome(target, source) {
    return Boolean(target && source && target.id !== source.id && target.source !== source.source);
}
function candidateCustodyMatches(candidate, user, sourceHome, input, op) {
    const distinctFromSource = input.sourcePodUid ? !sourceHome && !user.home.computer : candidateUsesFreshHome(candidate.home, sourceHome);
    const phaseMatches = candidate.phase === "preparing" ? distinctFromSource :
        op.restoreAttempt?.phase === "acknowledged" && candidate.home?.id === sourceHome?.id;
    return phaseMatches && candidate.uid === input.uid && candidate.instanceId === input.targetInstanceId &&
        candidate.sourceGatewayId === input.fromGatewayId && candidate.sourceAssignmentEpoch === input.expectedSourceEpoch &&
        isDeepStrictEqual(candidate.targetRelease, input.targetRelease);
}
function requireSourcePlacement(state, input, allowCancelled = false) {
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
    if (!sourceLeaseMatches(user, input) || !targetLeaseMatches(state.target, user)) {
        throw new Error("durable rebuild source activation ownership changed");
    }
    return sourceAssignment;
}
function isOwnQuiesce(state, input) {
    return state.sourceAssignment?.state === "quiescing" && state.sourceAssignment.updatedByOperationId === input.operationId &&
        state.user.fences.migration?.operationId === input.operationId;
}
function targetRestoreHeld(runtime, operationId) {
    const process = runtime.heartbeat.openclawProcess;
    return (process?.state === "held" && process.migrationId === null) ||
        ((process?.state === "held" || process?.state === "hydrated") && process.migrationId === `mig-${operationId}`);
}
function hasForeignSourceFence(state, input) {
    return unsettledUserFences(state.user.fences).some(name => name !== "migration" &&
        (name !== "computerRecovery" || !state.saved || state.user.fences.computerRecovery?.operationId !== input.operationId));
}
function sourceLeaseMatches(user, input) {
    const lease = user.activationLease;
    if (input.wakeLease) {
        return lease?.leaseId === input.wakeLease.leaseId && lease.generation === input.wakeLease.generation && lease.status === "requested";
    }
    if (!lease)
        return true;
    if (!input.sourcePodUid)
        return lease.status === "active" && lease.targetGatewayId === input.fromGatewayId;
    return lease.status === "parked" || lease.status === "requested" ||
        (lease.status === "provisioning" && lease.targetGatewayId === input.toGatewayId);
}
function targetLeaseMatches(target, user) {
    const lease = user.activationLease;
    return !lease || (target.allocation?.leaseId === lease.leaseId && target.allocation.generation === lease.generation);
}
export async function readDurableRebuildProgress(store, input, allowCancelled = false) {
    return store.transaction({ label: "durable-rebuild.read-progress", readOnly: true }, async (tx) => {
        const state = await readRebuild(tx, input, "running");
        if (state.op.restoreAttempt === undefined)
            requireSourcePlacement(state, input, allowCancelled);
        const { saved, sourceWriter, targetVm, op } = state;
        return { saved: saved !== null, reserved: op.restoreAttempt !== undefined, disks: saved?.disks,
            exclusion: op.restoreAttempt?.sharedSourceExclusion, restorePending: op.restoreAttempt?.phase !== "acknowledged",
            writers: { source: sourceWriter, target: targetVm } };
    });
}
export async function setDurableRebuildSourceAdmission(store, input, writer, gate, now) {
    await store.transaction({ label: "durable-rebuild.source-admission" }, async (tx) => {
        const state = await readRebuild(tx, input, "running");
        const assignment = requireSourcePlacement(state, input, gate === "serving");
        if (state.saved || !isDeepStrictEqual(state.sourceWriter, writer) || state.op.cutoverCommittedAt !== undefined) {
            throw new Error("durable rebuild source admission no longer owns its virtual machine");
        }
        if (assignment.state === gate)
            return;
        await markAssignmentStateInTransaction(tx, {
            uid: input.uid, slug: input.slug, gatewayId: input.fromGatewayId, epoch: input.expectedSourceEpoch,
            state: gate, updatedByOperationId: input.operationId,
            expected: { state: assignment.state, updatedAt: assignment.updatedAt, updatedByOperationId: assignment.updatedByOperationId },
        }, now);
    });
}
export async function saveDurableRebuild(store, input, checkpoint, now) {
    await store.transaction({ label: "durable-rebuild.save" }, async (tx) => {
        const state = await readRebuild(tx, input, "running");
        const { source, user, sourceWriter, targetVm } = state;
        requireSourcePlacement(state, input);
        if (state.saved)
            return;
        const workspace = user.workspaceCheckpoint;
        const commits = parseWorkspaceCheckpoint(workspace?.commits);
        const schedule = parseScheduleCheckpoint(checkpoint.scheduleSnapshot);
        const migrationId = `mig-${input.operationId}`;
        const disks = readDisks(checkpoint.disks);
        if (!disks || !workspace || !commits || !schedule || !hasSaveReceipts(state, input, checkpoint, now, { disks, schedule, workspace })) {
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
            await tx.gateways.roots.patch(input.fromGatewayId, { desiredStatus: "paused", updatedBy: input.operationId, updatedAt: now }, { revision: source.revision });
        }
        await tx.journal.operations.patch(input.operationId, { sourceRuntimeRecovery: saved, lastProgressAt: now }, { status: ["running"], startedAt: input.claimStartedAt });
    });
}
function hasSaveReceipts(state, input, checkpoint, now, verified) {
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
function rebuildReservedSourceMatches(source, input, committed) {
    if (committed)
        return source === null;
    return source?.state === "quiescing" && source.slug === input.slug && source.epoch === input.expectedSourceEpoch &&
        source.updatedByOperationId === input.operationId;
}
function savedExclusionMatches(state, input, excluded, schedule) {
    const sourceIdentity = "podUid" in excluded ? { podUid: excluded.podUid } : excluded;
    return [
        isDeepStrictEqual(state.saved?.source, sourceIdentity),
        !("instanceId" in excluded) || (state.source.desiredStatus === "paused" && state.source.updatedBy === input.operationId),
        schedule.operationId === `mig-${input.operationId}`, state.transfer?.targetGatewayId === input.toGatewayId,
        state.transfer?.sourceGatewayId === input.fromGatewayId,
    ].every(Boolean);
}
function resumeReservedRebuild(state, input, excluded, targetEpoch) {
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
    ].every(Boolean))
        throw new Error("durable rebuild restore ownership changed");
    return !committed;
}
async function assertExcludedRebuildSource(tx, user, input, excludedSource) {
    const { uid, slug, fromGatewayId } = input;
    const fence = user.fences.computerRecovery;
    if ("instanceId" in excludedSource && (!fence || fence.instanceId !== excludedSource.instanceId || fence.gatewayId !== fromGatewayId ||
        fence.assignmentEpoch !== input.expectedSourceEpoch))
        throw new Error("durable rebuild source exclusion fence changed");
    if ("podUid" in excludedSource && !isDeepStrictEqual(excludedSource.excludedAgentIds, await readSharedRebuildAgentIds(tx, uid, slug))) {
        throw new Error("durable rebuild Shared source unmount did not cover its exact agent roster");
    }
}
export async function assertPlannedRebuildReclaim(tx, op) {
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
export async function reserveDurableRebuild(store, input, excludedSource, now) {
    return store.transaction({ label: "durable-rebuild.reserve" }, async (tx) => {
        const state = await readRebuild(tx, input, "running");
        const { op, saved, transfer, user, candidateHome, sourceHome } = state;
        const targetEpoch = input.expectedSourceEpoch + 1;
        const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
        if (!saved || !schedule || !savedExclusionMatches(state, input, excludedSource, schedule)) {
            throw new Error("durable rebuild has no saved and excluded source");
        }
        const restore = { targetEpoch, expectedSystemConfigCommit: saved.expectedSystemConfigCommit, workspaceCommits: saved.workspaceCommits, schedule };
        if (op.restoreAttempt)
            return { ...restore, restorePending: resumeReservedRebuild(state, input, excludedSource, targetEpoch) };
        requireSourcePlacement(state, input);
        const { uid, slug, toGatewayId, fromGatewayId, operationId, claimStartedAt } = input;
        await assertExcludedRebuildSource(tx, user, input, excludedSource);
        const handoff = { uid, slug, migrationId: `mig-${op.id}`, fromGatewayId, toGatewayId, stageAfterCutover: true };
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
            restoreAttempt: dispatch, schedulerHandoff: handoff, lastProgressAt: now,
        }, { status: ["running"], startedAt: claimStartedAt });
        return { ...restore, restorePending: true };
    });
}
function automaticSharedRootMatches(root, release, role) {
    const active = root.desiredStatus === "running" || (role === "source" && root.desiredStatus === "draining");
    return [root.gatewayClass === "shared", !root.ownerUid, !root.builderSlug, !root.retirementClaim, !root.runtimeRestartFence,
        active, root.liveRelease === release.release, role === "source" || root.desiredRelease === release.release].every(Boolean);
}
function automaticSharedRegistryMatches(runtime, selection, now) {
    const observed = runtime.kubernetes;
    const [pod] = observed?.pods ?? [];
    return observed && [
        runtime.runtime === "cluster", runtime.release === selection.release.release,
        runtime.openclawHealthyBuild === selection.release.openclawSourceSha,
        observed.status === "ready", observed.totalPods === 1, observed.readyPods === 1,
        observed.observedAt <= now, observed.observedAt >= now - GATEWAY_UNREACHABLE_AFTER_MS,
        observed.pods?.length === 1, typeof selection.uid === "string", typeof selection.name === "string",
        pod?.uid === selection.uid, pod?.name === selection.name,
    ].every(Boolean);
}
async function automaticSharedWriterMatches(tx, gatewayId, selection, role, now) {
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
async function readAutomaticSharedClaim(tx, { operationId, claimStartedAt }) {
    const op = await tx.journal.operations.get(operationId);
    const input = op?.input;
    if (!op || !input || ![
        op.kind === MIGRATE_USER, op.origin === "automatic", op.status === "running", op.startedAt === claimStartedAt,
        input.durableRebuild === true, input.source === CONTINUOUS_PLACEMENT_SOURCE,
    ].every(Boolean))
        throw new Error("automatic Shared rebuild claim changed");
    return readAutomaticSharedSelection(op);
}
function readAutomaticSharedSelection(op) {
    const { input } = op;
    const { uid, slug, fromGatewayId, toGatewayId } = automaticSharedIdentity(input);
    const { expectedSourceEpoch } = input;
    const sourceRelease = input.sourceRelease;
    const targetRelease = input.targetRelease;
    const target = input.plannedSharedRestore;
    if (typeof expectedSourceEpoch !== "number" || !validEpoch(expectedSourceEpoch) ||
        !validRelease(sourceRelease) || !validRelease(targetRelease) || sourceRelease.payloadHash === targetRelease.payloadHash) {
        throw new Error("automatic Shared rebuild immutable selection changed");
    }
    const sourcePod = { uid: input.sourcePodUid, name: input.sourcePodName };
    const targetPod = { uid: target?.targetPodUid, name: target?.targetPodName };
    return { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod };
}
function automaticSharedIdentity(input) {
    const { uid, userSlug: slug, fromGatewayId, toGatewayId } = input;
    if (typeof uid !== "string" || typeof slug !== "string" || typeof fromGatewayId !== "string" ||
        typeof toGatewayId !== "string" || fromGatewayId === toGatewayId) {
        throw new Error("automatic Shared rebuild placement identity changed");
    }
    return { uid, slug, fromGatewayId, toGatewayId };
}
function automaticSharedUserMatches(user, slug, gatewayId) {
    return [user.slug === slug, user.gateway?.gatewayId === gatewayId, user.openclaw.status === "complete",
        user.openclaw.managedBy !== "operator", accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined })].every(Boolean);
}
function hasOnlyAutomaticSharedSourceFences(user, allowed = []) {
    const { pendingNativeSchedulerRetirement: _retirement, ...fences } = user.fences;
    return !unsettledUserFences(fences).some(name => !allowed.includes(name));
}
async function ownsAutomaticSharedSource(tx, user, scope) {
    return user !== null && automaticSharedUserMatches(user, scope.slug, scope.fromGatewayId) &&
        user.fences.migration?.operationId === scope.op.id && hasOnlyAutomaticSharedSourceFences(user, ["migration"]) &&
        await readNativeSchedulerRetirementCustody(tx, user) === "confirmed";
}
function holdsAutomaticSharedSource(source, scope) {
    return Boolean(source && [source.gatewayId === scope.fromGatewayId, source.slug === scope.slug, source.epoch === scope.expectedSourceEpoch,
        source.state === "quiescing", source.updatedByOperationId === scope.op.id].every(Boolean));
}
export async function saveAutomaticSharedRebuild(store, claim, checkpoint, now = Date.now()) {
    const { operationId, claimStartedAt } = claim;
    return store.transaction({ label: "automatic-shared-rebuild.save" }, async (tx) => {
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
        if (prior)
            return prior;
        const roster = await readSharedRebuildAgentIds(tx, uid, slug);
        const { commits, schedule } = parseAutomaticSharedSourceCheckpoint(scope, user, source, { checkpoint, roster }, now);
        const saved = { kind: DURABLE_REBUILD, sourceEpoch: expectedSourceEpoch, expectedSystemConfigCommit: checkpoint.systemConfigCommit,
            workspaceCommits: commits, flushStartedAt: checkpoint.flushStartedAt, savedAt: now };
        await tx.users.scheduleTransfers.put(uid, { migrationId: schedule.operationId, slug, sourceGatewayId: fromGatewayId, targetGatewayId: toGatewayId,
            nativeExport: { agentIds: schedule.agentIds, snapshot: schedule }, records: [], skipped: [], snapshotAt: now });
        await tx.journal.operations.patch(operationId, { sourceRuntimeRecovery: saved, lastProgressAt: now }, { revision: op.revision, status: ["running"], startedAt: claimStartedAt });
        return saved;
    });
}
function priorAutomaticSharedCheckpoint(scope, transfer) {
    const { op, expectedSourceEpoch, fromGatewayId, toGatewayId } = scope;
    const saved = op.sourceRuntimeRecovery;
    if (saved && transfer && [saved.kind === DURABLE_REBUILD, saved.sourceEpoch === expectedSourceEpoch, transfer.snapshotAt === saved.savedAt,
        transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === toGatewayId].every(Boolean))
        return saved;
    if (saved !== undefined || transfer !== null || op.cancellationRequestedAt !== undefined) {
        throw new Error("automatic Shared rebuild source checkpoint already claimed");
    }
    return null;
}
function parseAutomaticSharedSourceCheckpoint(scope, user, source, { checkpoint, roster }, now) {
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
        isDeepStrictEqual([...schedule.agentIds].sort(), roster), schedule.jobs.every(job => roster.includes(job.agentId)),
    ].every(Boolean)) {
        throw new Error("automatic Shared rebuild requires same-epoch Git, config and tenant scheduler receipts");
    }
    return { commits, schedule };
}
export async function reserveAutomaticSharedRebuild(store, claim, exclusion, now = Date.now()) {
    const { operationId, claimStartedAt } = claim;
    return store.transaction({ label: "automatic-shared-rebuild.reserve" }, async (tx) => {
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
        if (intent) {
            if (!committed)
                await assertAutomaticSharedDispatchSourceFences(tx, user, op.id);
            assertExistingAutomaticSharedDispatch(scope, { target, intent, user, committed, exclusion });
            return { ...restore, restorePending: !committed };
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
            lastProgressAt: now,
        }, { revision: op.revision, status: ["running"], startedAt: claimStartedAt });
        return { ...restore, restorePending: true };
    });
}
async function assertAutomaticSharedDispatchSourceFences(tx, user, operationId) {
    if (user.fences.migration?.operationId !== operationId ||
        !hasOnlyAutomaticSharedSourceFences(user, ["migration", "restoreFence"]) ||
        await readNativeSchedulerRetirementCustody(tx, user) !== "confirmed") {
        throw new Error("automatic Shared rebuild restore fence or native retirement authority changed");
    }
}
function assertExistingAutomaticSharedDispatch(scope, { target, intent, user, committed, exclusion, }) {
    if (!target || ![
        target.epoch === scope.expectedSourceEpoch + 1, target.updatedByOperationId === scope.op.id,
        target.state === (committed ? "serving" : "migrating"), intent.phase === (committed ? "acknowledged" : "dispatched"),
        intent.freshRuntimeStores === true, isDeepStrictEqual(intent.targetRelease, scope.targetRelease),
        isDeepStrictEqual(intent.sharedSourceExclusion, exclusion), committed || currentSharedDispatch(user.fences.restoreFence, intent),
    ].every(Boolean))
        throw new Error("automatic Shared rebuild lost the original restore dispatch");
}
function readStoredAutomaticSharedRestore(scope, transfer) {
    const { op, expectedSourceEpoch, slug, fromGatewayId, toGatewayId, targetPod } = scope;
    const migrationId = `mig-${op.id}`;
    const targetEpoch = expectedSourceEpoch + 1;
    const saved = op.sourceRuntimeRecovery;
    const workspaceCommits = parseWorkspaceCheckpoint(saved?.workspaceCommits);
    const schedule = parseScheduleCheckpoint(transfer?.nativeExport?.snapshot);
    const expectedSystemConfigCommit = saved?.expectedSystemConfigCommit;
    const preflight = saved?.targetPreflight;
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
function currentSharedDispatch(fence, intent) {
    if (!fence || typeof fence !== "object")
        return false;
    const current = fence;
    return current.phase === "dispatched" && current.attemptId === intent.attemptId &&
        current.operationId === intent.operationId && current.assignmentEpoch === intent.assignmentEpoch &&
        isDeepStrictEqual(current.plannedSharedRestore, intent.plannedSharedRestore) &&
        isDeepStrictEqual(current.sharedSourceExclusion, intent.sharedSourceExclusion);
}
export async function recordAutomaticSharedPreflight(store, claim, report, now = Date.now()) {
    await store.transaction({ label: "automatic-shared-rebuild.preflight" }, async (tx) => {
        const scope = await readAutomaticSharedClaim(tx, claim);
        const { op, uid, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = scope;
        const [source, user, targetMatches, sourceMatches] = await Promise.all([
            tx.gateways.assignments.get(fromGatewayId, uid), tx.users.records.get(uid),
            automaticSharedWriterMatches(tx, toGatewayId, { ...targetPod, release: targetRelease }, "target", now),
            automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
        ]);
        const saved = op.sourceRuntimeRecovery;
        const skippedSettings = normalizeDurableConfigOmissions(report.skippedSettings);
        if (!saved || ![
            targetMatches, sourceMatches, skippedSettings, !op.restoreAttempt, op.cutoverCommittedAt === undefined,
            saved.kind === DURABLE_REBUILD, saved.sharedSourceRollback === undefined, saved.sourceEpoch === expectedSourceEpoch,
            matchesHash(report.configRevision, CONFIG_COMMIT), report.configRevision === saved.expectedSystemConfigCommit,
            await ownsAutomaticSharedSource(tx, user, scope), holdsAutomaticSharedSource(source, scope),
        ].every(Boolean)) {
            throw new Error("automatic Shared rebuild preflight has lost its source checkpoint or exact destination");
        }
        const targetPreflight = { configRevision: report.configRevision, skippedSettings, targetPodUid: targetPod.uid };
        if (saved.targetPreflight !== undefined) {
            if (isDeepStrictEqual(saved.targetPreflight, targetPreflight))
                return;
            throw new Error("automatic Shared rebuild immutable target preflight changed");
        }
        await tx.journal.operations.patch(claim.operationId, { sourceRuntimeRecovery: { ...saved, targetPreflight }, lastProgressAt: now }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
    });
}
export async function beginAutomaticSharedExclusion(store, claim, now = Date.now()) {
    return store.transaction({ label: "automatic-shared-rebuild.begin-exclusion" }, async (tx) => {
        const scope = await readAutomaticSharedClaim(tx, claim);
        const { op, uid, slug, fromGatewayId, toGatewayId, expectedSourceEpoch, sourceRelease, targetRelease, sourcePod, targetPod } = scope;
        const saved = op.sourceRuntimeRecovery;
        const preflight = saved?.targetPreflight;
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
            if (isDeepStrictEqual(saved.sharedSourceExclusionStarted, exclusion))
                return exclusion;
            throw new Error("automatic Shared rebuild source exclusion scope changed");
        }
        if (op.cancellationRequestedAt !== undefined)
            throw new Error("automatic Shared rebuild was cancelled before source exclusion");
        await tx.journal.operations.patch(claim.operationId, {
            sourceRuntimeRecovery: { ...saved, sharedSourceExclusionStarted: exclusion }, lastProgressAt: now,
        }, { revision: op.revision, status: ["running"], startedAt: claim.claimStartedAt });
        return exclusion;
    });
}
export async function recordAutomaticSharedSourceExclusion(store, claim, exclusion, now = Date.now()) {
    await store.transaction({ label: "automatic-shared-rebuild.confirm-exclusion" }, async (tx) => {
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
        ].every(Boolean))
            throw new Error("automatic Shared source exclusion acknowledgement changed");
        if (recovery.sharedSourceExclusionConfirmed !== undefined) {
            if (isDeepStrictEqual(recovery.sharedSourceExclusionConfirmed, exclusion))
                return;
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
    name = "SharedRebuildRetryRefused";
}
function sharedRebuildRetryId(operationId) {
    return "placement-" + createHash("sha256").update("shared-rebuild-retry\0").update(operationId).digest("hex").slice(0, 32);
}
function completedSharedCompensation(op) {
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
function readCompensatedSharedRebuild(op) {
    if (!op || !completedSharedCompensation(op))
        throw new SharedRebuildRetryRefused("operation has no verified completed Shared source rollback");
    let scope;
    try {
        scope = readAutomaticSharedSelection(op);
    }
    catch {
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
function matchesSharedRetryChild(child, previous) {
    const { uid, slug, fromGatewayId, toGatewayId, op } = previous;
    return [child.kind === MIGRATE_USER, child.origin === "automatic", child.createdBy === PLACEMENT_MIGRATION_ACTOR,
        child.id === sharedRebuildRetryId(op.id), child.inputUid === uid, child.gatewayId === toGatewayId,
        child.input.uid === uid, child.input.userSlug === slug, child.input.fromGatewayId === fromGatewayId,
        child.input.toGatewayId === toGatewayId, child.input.source === CONTINUOUS_PLACEMENT_SOURCE,
        child.input.sharedRebuildRetryOf === op.id, typeof child.input.sharedRebuildRetryAuditId === "string",
    ].every(Boolean);
}
function completedRollbackStep(op, name, status) {
    const steps = op.attemptHistory?.at(-1)?.steps.filter(step => step.name === name) ?? [];
    const [step] = steps;
    return steps.length === 1 && step?.status === status && validClaimStart(step.completedAt) ? step.completedAt : undefined;
}
function savedRollbackCheckpointMatches(previous, savedAt) {
    const { op, expectedSourceEpoch } = previous;
    const saved = op.sourceRuntimeRecovery;
    const scheduleAt = completedRollbackStep(op, "save-schedules", "done");
    const sourceAt = completedRollbackStep(op, "save-source", "done");
    const failedPreflightAt = completedRollbackStep(op, "preflight-target", "failed");
    const resumeAt = completedRollbackStep(op, "resume-source-scheduler", "done");
    const flushAt = saved?.flushStartedAt;
    if (!validClaimStart(scheduleAt) || !validClaimStart(sourceAt) || !validClaimStart(failedPreflightAt) ||
        !validClaimStart(resumeAt) || !validClaimStart(flushAt) || !validClaimStart(op.startedAt))
        return false;
    return [saved?.kind === DURABLE_REBUILD, saved?.sourceEpoch === expectedSourceEpoch, saved?.savedAt === savedAt,
        saved?.targetPreflight === undefined, matchesHash(saved?.expectedSystemConfigCommit, CONFIG_COMMIT),
        parseWorkspaceCheckpoint(saved?.workspaceCommits) !== null, op.startedAt <= scheduleAt, scheduleAt <= flushAt,
        flushAt <= sourceAt, sourceAt <= savedAt, savedAt <= failedPreflightAt, failedPreflightAt <= resumeAt,
    ].every(Boolean);
}
function compensatedScheduleTransferMatches(previous, transfer) {
    if (!transfer)
        return isDeepStrictEqual(previous.op.sourceRuntimeRecovery, { sharedSourceRollback: "complete" });
    const { op, slug, fromGatewayId, toGatewayId } = previous;
    const migrationId = `mig-${op.id}`;
    const schedule = parseScheduleCheckpoint(transfer.nativeExport?.snapshot);
    if (!schedule)
        return false;
    return [transfer.migrationId === migrationId, schedule.operationId === migrationId, transfer.slug === slug,
        transfer.sourceGatewayId === fromGatewayId, transfer.targetGatewayId === toGatewayId,
        isDeepStrictEqual(transfer.nativeExport?.agentIds, schedule.agentIds), schedule.jobs.every(job => schedule.agentIds.includes(job.agentId)),
        Array.isArray(transfer.records) && transfer.records.length === 0, Array.isArray(transfer.skipped) && transfer.skipped.length === 0,
        transfer.restoreAttemptedTo === undefined, transfer.restoreAttemptedAt === undefined, transfer.restoredTo === undefined,
        transfer.restoredAt === undefined, transfer.restoreFailures === undefined,
        savedRollbackCheckpointMatches(previous, transfer.snapshotAt),
    ].every(Boolean);
}
async function requireCompensatedSharedAuthority(tx, previous, now, child) {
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
    ].every(Boolean))
        throw new SharedRebuildRetryRefused("Shared rebuild rollback no longer has its original sole source and empty target");
}
export async function retryRolledBackSharedRebuild(tx, { operationId, auditId, now, }) {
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
    if (!auditId)
        return result;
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
async function requireSharedRetryAudit(tx, auditId, { operationId, retryOperationId }) {
    const audit = await tx.journal.audits.get(auditId);
    if (audit?.mutation.kind !== SHARED_ROLLBACK_RETRY_MUTATION || audit.target.operationId !== operationId ||
        audit.target.retryOperationId !== retryOperationId || !audit.actor || audit.forced || !audit.actionClaimId ||
        !((audit.status === "in-progress" && audit.lifecycleStage === "action-started") ||
            (audit.status === "completed" && audit.outcome === "completed"))) {
        throw new SharedRebuildRetryRefused("Shared rebuild retry has no exact operator audit");
    }
}
export async function isCompensatedSharedRebuildRetryParent(tx, child, parent) {
    try {
        const previous = readCompensatedSharedRebuild(parent);
        const auditId = child.input.sharedRebuildRetryAuditId;
        if (typeof auditId !== "string" || !matchesSharedRetryChild(child, previous))
            return false;
        await requireSharedRetryAudit(tx, auditId, { operationId: parent.id, retryOperationId: child.id });
        return true;
    }
    catch (error) {
        if (error instanceof SharedRebuildRetryRefused)
            return false;
        throw error;
    }
}
async function assertCompensatedSharedRetryClaim(tx, op, selection, now) {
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
export async function armAutomaticSharedRebuild(store, claim, selection, now = Date.now()) {
    await store.transaction({ label: "automatic-shared-rebuild.arm" }, async (tx) => {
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
        ].every(Boolean))
            throw new Error("automatic Shared rebuild cannot replace existing custody");
        const { uid, slug, fromGatewayId, toGatewayId } = automaticSharedIdentity(input);
        if (input.sharedRebuildRetryOf !== undefined) {
            await assertCompensatedSharedRetryClaim(tx, op, selection, now);
        }
        else if (continuousPlacementMigrationOperationId({ uid, builderSlug: slug, fromGatewayId, toGatewayId, sourceAssignmentEpoch }) !== op.id) {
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
        ].every(Boolean))
            throw new Error("automatic Shared rebuild cannot take source custody");
        const retirement = await readNativeSchedulerRetirementCustody(tx, user);
        if (retirement === "missing-journal") {
            throw new SharedRetirementJournalMissingError("automatic Shared rebuild requires the prior native retirement journal");
        }
        if (retirement !== "confirmed")
            throw new Error("automatic Shared rebuild cannot take source custody");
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
export async function setAutomaticSharedSourceRollback(store, claim, phase, now = Date.now()) {
    return store.transaction({ label: "automatic-shared-rebuild.rollback" }, async (tx) => {
        const scope = await readAutomaticSharedClaim(tx, claim);
        const { op, uid, slug, fromGatewayId, expectedSourceEpoch, sourceRelease, sourcePod } = scope;
        const saved = op.sourceRuntimeRecovery;
        if (op.restoreAttempt || op.cutoverCommittedAt !== undefined || saved?.sharedSourceExclusionStarted !== undefined)
            return false;
        if (saved?.sharedSourceRollback === "complete")
            return true;
        const [user, assignments, originalWriter] = await Promise.all([
            tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
            automaticSharedWriterMatches(tx, fromGatewayId, { ...sourcePod, release: sourceRelease }, "source", now),
        ]);
        const [source] = assignments;
        if (!originalWriter || assignments.length !== 1 || !await ownsAutomaticSharedSource(tx, user, scope) || !holdsAutomaticSharedSource(source, scope))
            return false;
        if (phase === "complete") {
            if (saved?.sharedSourceRollback !== "started")
                throw new Error("automatic Shared source rollback has no dispatch");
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

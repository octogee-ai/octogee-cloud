export { builderHasActiveEnvironmentRollout } from "./environment-builder-rollout.js";
import { createHash } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { parseAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { requireClientPlacementOwner } from "./placement-automation-owner.js";
import { markAssignmentStateInTransaction } from "./fleet-state.js";
import { durableRebuildAllowsSourceHome, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk } from "./durable-rebuild-home.js";
export { durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import { readGatewayArtifactInStore } from "./gateway-live-release.js";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";
const CONFIG_COMMIT = /^[a-f0-9]{40}$/;
const SOURCE_SHA = /^[a-f0-9]{40}$/;
const PAYLOAD_HASH = /^[a-f0-9]{64}$/;
export class DurableRebuildApprovalChangedError extends Error {
    name = "DurableRebuildApprovalChangedError";
}
export async function readSharedRebuildAgentIds(state, uid, slug) {
    const [user, stores] = await Promise.all([state.users.records.get(uid), state.users.agentStores.list(uid)]);
    if (user?.slug !== slug)
        throw new Error("durable rebuild Shared agent owner changed");
    const ids = [...new Set([workspaceDefaultAgentId(slug), ...(user.openclaw.agentId ? [user.openclaw.agentId] : []),
            ...user.agents.agentIds, ...stores.flatMap(store => store.kind === "agent" ? [store.agentId] : [])])].sort();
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
    if (value?.kind !== "durable-rebuild" || !value.source || !value.target || !value.workspaceCommits ||
        !value.expectedSystemConfigCommit || !CONFIG_COMMIT.test(value.expectedSystemConfigCommit) ||
        !value.savedAt || !readDisks(value.disks))
        return null;
    return value;
}
async function readRebuild(tx, input) {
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
    if (![validOperationOwner(op, user, input), sourceRootMatches(source, input),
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
function validOperationOwner(op, user, input) {
    return [
        op.status === "running", op.kind === "migrate-user", op.origin === (input.wakeLease ? "automatic" : "operator"),
        op.input.source === "operator-durable-rebuild", isDeepStrictEqual(readDurableRebuildRequest(op), input),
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
        const state = await readRebuild(tx, input);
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
        const state = await readRebuild(tx, input);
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
        const state = await readRebuild(tx, input);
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
export async function reserveDurableRebuild(store, input, excludedSource, now) {
    return store.transaction({ label: "durable-rebuild.reserve" }, async (tx) => {
        const state = await readRebuild(tx, input);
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
            gatewayId: toGatewayId, uid, slug, state: "migrating", source: "migrate-user",
            epoch: targetEpoch, createdAt: now, updatedAt: now, updatedByOperationId: operationId,
        });
        await tx.users.records.setFence(uid, "restoreFence", dispatch, "absent");
        await tx.journal.operations.patch(operationId, {
            restoreAttempt: dispatch, schedulerHandoff: handoff, lastProgressAt: now,
        }, { status: ["running"], startedAt: claimStartedAt });
        return { ...restore, restorePending: true };
    });
}

import { isDeepStrictEqual } from "node:util";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { readWorkspaceMigrationMarker } from "@octogee/shared/types/workspace-migration";
import { MigrationRpcError } from "./fleet-migration-client.js";
import { restoreScheduleTransfer, scheduleRestoreRecord } from "./fleet-migration-runner.js";
import { markAssignmentStateInTransaction } from "./fleet-state.js";
import { OPERATION_AUDIT_RETENTION_MS } from "./operation-audit.js";
import { PlacementPreconditionFailed } from "./placement-refusal.js";
const MIGRATE_USER_KIND = "migrate-user";
const SOURCE_HELD_STEP = "quiesce-source";
const TARGET_UNMOUNTED_STEP = "rollback:unmount-target";
const INGRESS_RESUMED_STEP = "rollback:resume-ingress";
const ROLLBACK_STEP_PREFIX = "rollback:";
const STORE_HANDOFF_STEP = "final-sync-state";
const SOURCE_FLUSHED_STEP = "flush-source";
const FORWARD_RETRY_STEP = "keys-sync-state";
const FAILURES_BEFORE_STORE_HANDOFF = new Set([SOURCE_HELD_STEP, SOURCE_FLUSHED_STEP]);
const SOURCE_KEYS_PATH_PREFIX = "customer-keys/";
const CLEAR = { clear: true };
const NOT_STRANDED = "source-not-stranded";
const IN_FLIGHT = "migration-in-flight";
const NOT_PROVEN = "rollback-not-proven";
const STATE_CHANGED = "fleet-state-changed";
const ACCOUNT_NOT_ACTIVE = "account-not-active";
const SOURCE_RETIRED = "source-gateway-retired";
const SOURCE_PAUSED = "source-gateway-paused";
const TRANSFER_MISSING = "schedule-transfer-missing";
const OUTCOME_UNKNOWN = "outcome-unknown";
export class StrandedSourceGatewayCallFailed extends Error {
    gatewayId;
    operationId;
    gatewayAnswered;
    code;
    constructor(input) {
        super(input.message, { cause: input.cause });
        this.name = "StrandedSourceGatewayCallFailed";
        this.gatewayId = input.gatewayId;
        this.operationId = input.operationId;
        this.code = input.code;
        this.gatewayAnswered = input.cause instanceof MigrationRpcError;
    }
}
export class StrandedSourceResumeFailed extends StrandedSourceGatewayCallFailed {
    constructor(source, cause) {
        const reason = cause instanceof Error ? cause.message : String(cause);
        super({ gatewayId: source.gatewayId, operationId: source.operationId, code: "source-resume-failed", cause,
            message: `source ingress on ${source.gatewayId} not resumed for ${source.slug}: ${reason}` });
        this.name = "StrandedSourceResumeFailed";
    }
}
function firstRefusal(checks) {
    const refused = checks.find(([failed]) => failed);
    return refused ? [refused[1], refused[2]] : null;
}
function refuse([reasonCode, message]) {
    throw new PlacementPreconditionFailed(reasonCode, message);
}
function rollbackTailFits(unmount, after) {
    if (unmount.status === "failed")
        return after.length === 0;
    const [resume] = after;
    return unmount.status === "done" && after.length === 1 &&
        resume.name === INGRESS_RESUMED_STEP && (resume.status === "failed" || resume.status === "done");
}
function sourceClosingRollback(steps) {
    const unmountAt = steps.findIndex((step) => step.name === TARGET_UNMOUNTED_STEP);
    if (unmountAt < 1)
        return null;
    const unmount = steps[unmountAt];
    const failed = steps[unmountAt - 1];
    const completed = steps.slice(0, unmountAt - 1);
    const fits = [
        rollbackTailFits(unmount, steps.slice(unmountAt + 1)),
        failed.status === "failed" && FAILURES_BEFORE_STORE_HANDOFF.has(failed.name),
        completed.every((step) => step.status === "done" && !step.name.startsWith(ROLLBACK_STEP_PREFIX)),
        steps.filter((step) => step.name === SOURCE_HELD_STEP).length === 1,
        new Set(steps.map((step) => step.name)).size === steps.length,
    ].every(Boolean);
    return fits ? { failedStep: failed.name, targetUnmount: unmount.status } : null;
}
function gatewayRefusal(root, { gatewayId }, blocked = "its ingress cannot be resumed") {
    if (root === null)
        return [SOURCE_RETIRED, `gateway ${gatewayId} has no root; ${blocked}`];
    if (root.desiredStatus === "retired")
        return [SOURCE_RETIRED, `gateway ${gatewayId} is retired; ${blocked}`];
    if (root.desiredStatus === "paused")
        return [SOURCE_PAUSED, `gateway ${gatewayId} is paused; ${blocked} until it runs again`];
    return null;
}
function latestAttemptStartedAt(operation) {
    if (typeof operation.startedAt === "number")
        return operation.startedAt;
    const last = operation.attemptHistory?.at(-1)?.startedAt;
    return typeof last === "number" ? last : null;
}
function earlierAttempts(operation) {
    const history = operation.attemptHistory ?? [];
    const last = history.at(-1);
    const recordsLastClaim = last !== undefined && last.attempt === operation.attempts && last.startedAt === operation.startedAt;
    return recordsLastClaim ? history.slice(0, -1) : history;
}
function leftRollbackUnfinished(attempt) {
    if (!Array.isArray(attempt.steps))
        return true;
    const rollback = attempt.steps.filter((step) => step.name.startsWith(ROLLBACK_STEP_PREFIX));
    const handedStoresOff = attempt.steps.some((step) => step.name === STORE_HANDOFF_STEP);
    return rollback.some((step) => step.status !== "done") ||
        handedStoresOff && !rollback.some((step) => step.name === INGRESS_RESUMED_STEP);
}
function userRefusal(user, stranded, others) {
    const { uid } = user;
    const marker = readWorkspaceMigrationMarker({ migration: user.fences.migration });
    const fenceOwner = marker?.operationId ?? "no operation";
    return firstRefusal([
        [!accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }), ACCOUNT_NOT_ACTIVE,
            `user ${uid} account is ${user.accountLifecycle?.status ?? "not active"}; it is not served`],
        [user.fences.restoreFence !== undefined, STATE_CHANGED, `user ${uid} restore outcome is unresolved`],
        [user.fences.sourceTransferFence !== undefined, STATE_CHANGED, `user ${uid} source transfer outcome is unresolved`],
        [user.gateway?.gatewayId !== stranded.gatewayId, STATE_CHANGED,
            `user ${uid} is assigned to ${user.gateway?.gatewayId ?? "no gateway"}, not to ${stranded.gatewayId} where its assignment is quiescing`],
        [others.length > 0, STATE_CHANGED, `user ${uid} also holds an assignment on ${others.map((other) => other.gatewayId).join(", ")}`],
        [user.slug !== stranded.slug, STATE_CHANGED, `user ${uid} is ${user.slug ?? "unnamed"}, but its assignment on ${stranded.gatewayId} is for ${stranded.slug}`],
        [user.fences.migration !== undefined && marker?.operationId !== stranded.updatedByOperationId, STATE_CHANGED,
            `user ${uid} migration fence names ${fenceOwner}, not ${stranded.updatedByOperationId}`],
    ]);
}
function moveInput(operation) {
    const { uid, userSlug, fromGatewayId, toGatewayId, recoverSourceOnly } = operation.input;
    return { uid, userSlug, fromGatewayId, toGatewayId, recoverSourceOnly };
}
function movesUserOutOf(operation, stranded) {
    const input = moveInput(operation);
    return [
        operation.kind === MIGRATE_USER_KIND,
        input.uid === stranded.uid,
        input.userSlug === undefined || input.userSlug === stranded.slug,
        input.fromGatewayId === stranded.gatewayId,
        typeof input.toGatewayId === "string" && input.toGatewayId !== "" && input.toGatewayId !== stranded.gatewayId,
    ].every(Boolean);
}
const SHARED_FINAL_COPY = "shared-final-copy";
function shapeOf(operation) {
    return operation.schedulerHandoff?.forwardRecovery === undefined ? "rollback-left-source-closed" : SHARED_FINAL_COPY;
}
function ownerRefusal(operation, stranded) {
    const operationId = stranded.updatedByOperationId;
    if (operation === null)
        return [NOT_PROVEN, `operation ${operationId} that closed ${stranded.gatewayId} is not in the journal`];
    const endablePending = shapeOf(operation) === SHARED_FINAL_COPY && operation.status === "pending" && operation.startedAt === null;
    return firstRefusal([
        [!movesUserOutOf(operation, stranded), NOT_STRANDED, `operation ${operationId} is not a user move of ${stranded.uid} out of ${stranded.gatewayId}`],
        [(operation.status === "pending" && !endablePending) || operation.status === "running", IN_FLIGHT, `operation ${operationId} is ${operation.status}`],
        [operation.status !== "failed" && !endablePending, NOT_PROVEN, `operation ${operationId} is ${operation.status}, not failed`],
    ]);
}
function commonForwardStateChecks(operation, stranded) {
    const { id } = operation;
    return [
        [operation.cutoverCommittedAt !== undefined, NOT_PROVEN, `operation ${id} committed its cutover`],
        [operation.userMigrationV2 !== undefined, NOT_PROVEN, `operation ${id} holds forward migration state`],
        [operation.sourceTransferExecution !== undefined, NOT_PROVEN, `operation ${id} holds a source transfer`],
        [operation.cancellationRequestedAt !== undefined, NOT_PROVEN, `operation ${id} has a cancellation pending`],
        [latestAttemptStartedAt(operation) === null, NOT_PROVEN, `operation ${id} records no start, so its schedule transfer cannot be matched to its latest attempt`],
        [moveInput(operation).recoverSourceOnly === true, NOT_PROVEN, `operation ${id} is a source-only recovery`],
        [stranded.sharedSurgeForwardRecovery !== undefined, NOT_PROVEN,
            `the assignment of ${stranded.uid} on ${stranded.gatewayId} carries a forward recovery marker`],
    ];
}
function forwardStateRefusal(operation, stranded) {
    const { id } = operation;
    return firstRefusal([
        ...commonForwardStateChecks(operation, stranded),
        [!Array.isArray(operation.steps) || sourceClosingRollback(operation.steps) === null, NOT_PROVEN,
            `the recorded steps of operation ${id} do not show its target unmount tried and its source ingress left to resume`],
        [earlierAttempts(operation).some(leftRollbackUnfinished), NOT_PROVEN, `an earlier attempt of operation ${id} did not finish its rollback`],
    ]);
}
function sourceFlushedCheckpointHolds(operation, stranded) {
    const handoff = operation.schedulerHandoff;
    const checkpoint = handoff?.forwardRecovery;
    if (!handoff || !checkpoint)
        return false;
    return [
        checkpoint.schemaVersion === 1, checkpoint.phase === "source-flushed", checkpoint.sourceEpoch === stranded.epoch,
        checkpoint.sourceReconcile === undefined, checkpoint.offlineSourceRecovery === undefined, checkpoint.sharedTargetImportHold === undefined,
        handoff.uid === stranded.uid, handoff.slug === stranded.slug, handoff.fromGatewayId === stranded.gatewayId,
        handoff.toGatewayId === moveInput(operation).toGatewayId, handoff.stageAfterCutover === undefined, handoff.sourceRecovery === undefined,
        operation.schedulerHandoffReleased !== true,
    ].every(Boolean);
}
function recordedAttempts(operation) {
    const history = operation.attemptHistory ?? [];
    const last = history.at(-1);
    const recordsCurrentClaim = last !== undefined && last.attempt === operation.attempts && last.startedAt === operation.startedAt;
    const current = !recordsCurrentClaim && Array.isArray(operation.steps) && operation.steps.length > 0 ? [operation.steps] : [];
    return [...history.map((attempt) => Array.isArray(attempt.steps) ? attempt.steps : undefined), ...current];
}
function failedFinalCopy(steps) {
    const final = steps.at(-1), flushed = steps.at(-2), before = steps.slice(0, -1);
    return [
        final?.name === STORE_HANDOFF_STEP && final.status === "failed",
        flushed?.name === SOURCE_FLUSHED_STEP && flushed.status === "done",
        before.every((step) => step.status === "done" && !step.name.startsWith(ROLLBACK_STEP_PREFIX)),
        steps.filter((step) => step.name === SOURCE_HELD_STEP).length === 1,
        new Set(steps.map((step) => step.name)).size === steps.length,
    ].every(Boolean);
}
function forwardRetryOnly(steps) {
    return steps.length > 0 && steps.every((step) => step.name === FORWARD_RETRY_STEP && step.status === "failed");
}
function oneFailedFinalCopy(operation) {
    const attempts = recordedAttempts(operation);
    if (attempts.some((steps) => steps === undefined))
        return false;
    const recorded = attempts;
    const handoffs = recorded.flatMap((steps, index) => steps.some((step) => step.name === STORE_HANDOFF_STEP) ? [index] : []);
    if (handoffs.length !== 1)
        return false;
    const [handoff] = handoffs;
    return failedFinalCopy(recorded[handoff]) &&
        recorded.slice(handoff + 1).every(forwardRetryOnly) &&
        recorded.slice(0, handoff).every((steps) => steps.every((step) => !step.name.startsWith(ROLLBACK_STEP_PREFIX) || step.status === "done"));
}
function sharedFinalCopyRefusal(operation, stranded) {
    const { id } = operation;
    return firstRefusal([
        ...commonForwardStateChecks(operation, stranded),
        [!sourceFlushedCheckpointHolds(operation, stranded), NOT_PROVEN,
            `operation ${id} holds a forward recovery checkpoint that is not a flushed source at epoch ${stranded.epoch} on ${stranded.gatewayId}`],
        [!oneFailedFinalCopy(operation), NOT_PROVEN,
            `operation ${id} holds a forward recovery checkpoint, but its recorded attempts do not show one failed final copy after a completed flush`],
    ]);
}
function targetMountRefusal(targetRuntime, slug, targetGatewayId, now) {
    const heartbeat = targetRuntime?.heartbeat;
    const observedAt = heartbeat?.lastHeartbeatAt;
    const current = typeof observedAt === "number" && now - observedAt <= GATEWAY_UNREACHABLE_AFTER_MS;
    const holds = (slugs) => (slugs ?? []).includes(slug);
    return firstRefusal([
        [!current, NOT_PROVEN, `no current heartbeat from ${targetGatewayId} shows whether it mounts ${slug}`],
        [current && (holds(heartbeat?.mountedCustomers) || holds(heartbeat?.migratingIn)), STATE_CHANGED,
            `${targetGatewayId} reports ${slug} mounted`],
    ]);
}
function sharedGatewaysRefusal(gateways, stranded, targetGatewayId, now) {
    return firstRefusal([
        [gateways.source.gatewayClass !== "shared", NOT_PROVEN,
            `gateway ${stranded.gatewayId} is not a shared gateway; only a move between shared gateways keeps its agent stores with one owner`],
        [gateways.target?.gatewayClass !== "shared", NOT_PROVEN,
            `gateway ${targetGatewayId} is not a shared gateway; only a move between shared gateways keeps its agent stores with one owner`],
    ]) ?? targetMountRefusal(gateways.targetRuntime, stranded.slug, targetGatewayId, now);
}
function inFlightRefusal(active, stranded) {
    const blocking = active.find((operation) => {
        const input = operation.input;
        return operation.inputUid === stranded.uid || input.uid === stranded.uid || input.gatewayId === stranded.gatewayId;
    });
    return blocking ? [IN_FLIGHT, `${blocking.kind} operation ${blocking.id} is ${blocking.status}`] : null;
}
function quiescingAssignment(uid, assignments) {
    const quiescing = assignments.filter((assignment) => assignment.state === "quiescing");
    if (quiescing.length === 0)
        refuse([NOT_STRANDED, `user ${uid} has no quiescing assignment; nothing to restore`]);
    if (quiescing.length > 1) {
        refuse([STATE_CHANGED, `user ${uid} is quiescing on ${quiescing.map((assignment) => assignment.gatewayId).join(", ")}`]);
    }
    const [stranded] = quiescing;
    if (!stranded.updatedByOperationId) {
        refuse([NOT_STRANDED, `the quiescing assignment of ${uid} on ${stranded.gatewayId} names no operation`]);
    }
    return stranded;
}
function rollbackOutcome(move, shape) {
    if (shape === SHARED_FINAL_COPY)
        return { failedStep: STORE_HANDOFF_STEP, targetUnmountUnconfirmed: false };
    const rollback = sourceClosingRollback(move.steps);
    return { failedStep: rollback.failedStep, targetUnmountUnconfirmed: rollback.targetUnmount === "failed" };
}
async function readSharedGateways(tx, source, targetGatewayId) {
    const [target, targetRuntime] = await Promise.all([
        tx.gateways.roots.get(targetGatewayId),
        tx.fleetRegistry.get(targetGatewayId),
    ]);
    return { source, target, targetRuntime };
}
async function inspectStrandedSource(tx, uid, now) {
    const [user, assignments] = await Promise.all([
        tx.users.records.get(uid),
        tx.gateways.assignments.listForUid(uid),
    ]);
    if (user === null)
        refuse(["user-missing", `user ${uid} does not exist`]);
    const stranded = quiescingAssignment(uid, assignments);
    const operationId = stranded.updatedByOperationId;
    const [operation, active, root] = await Promise.all([
        tx.journal.operations.get(operationId),
        tx.journal.operations.listByStatus(["pending", "running"]),
        tx.gateways.roots.get(stranded.gatewayId),
    ]);
    const owned = ownerRefusal(operation, stranded);
    if (owned !== null)
        refuse(owned);
    const move = operation;
    const shape = shapeOf(move);
    const targetGatewayId = moveInput(move).toGatewayId;
    const shapeRefusal = shape === SHARED_FINAL_COPY ? sharedFinalCopyRefusal(move, stranded) : forwardStateRefusal(move, stranded);
    const gateways = shapeRefusal === null && root !== null && gatewayRefusal(root, stranded) === null && shape === SHARED_FINAL_COPY
        ? await readSharedGateways(tx, root, targetGatewayId) : null;
    const refusal = shapeRefusal
        ?? gatewayRefusal(root, stranded)
        ?? (gateways ? sharedGatewaysRefusal(gateways, stranded, targetGatewayId, now) : null)
        ?? userRefusal(user, stranded, assignments.filter((assignment) => assignment !== stranded))
        ?? inFlightRefusal(active.filter((candidate) => candidate.id !== operationId), stranded);
    if (refusal !== null)
        refuse(refusal);
    return {
        source: {
            uid,
            slug: stranded.slug,
            gatewayId: stranded.gatewayId,
            epoch: stranded.epoch,
            assignmentUpdatedAt: stranded.updatedAt,
            operationId,
            attemptStartedAt: latestAttemptStartedAt(move),
            targetGatewayId,
        },
        sourceDraining: root.desiredStatus === "draining",
        sharedSource: root.gatewayClass === "shared",
        ...rollbackOutcome(move, shape),
        shape,
        movePending: move.status === "pending",
        moveRevision: move.revision,
        moveError: move.error,
    };
}
function inspect(store, uid, now) {
    return store.transaction({ label: "stranded-source.read", readOnly: true }, (tx) => inspectStrandedSource(tx, uid, now));
}
export async function readStrandedSource(store, uid, now) {
    return (await inspect(store, uid, now)).source;
}
function clock(deps) {
    return deps.now ? deps.now().getTime() : Date.now();
}
async function inspectUnchanged(tx, source, now, during) {
    const current = await inspectStrandedSource(tx, source.uid, now);
    if (!isDeepStrictEqual(current.source, source)) {
        refuse([STATE_CHANGED, `the quiescing assignment of ${source.uid} on ${source.gatewayId} changed while ${during}`]);
    }
    return current;
}
async function endPendingMove(deps, source) {
    const now = clock(deps);
    await deps.store.transaction({ label: "stranded-source.end-pending-move" }, async (tx) => {
        const current = await inspectUnchanged(tx, source, now, "the pending move was ended");
        if (!current.movePending)
            refuse([STATE_CHANGED, `operation ${source.operationId} is no longer the pending move this repair read`]);
        await tx.journal.operations.patch(source.operationId, {
            status: "failed",
            completedAt: now,
            expireAt: now + OPERATION_AUDIT_RETENTION_MS,
            rolledBack: false,
            error: `${current.moveError ?? "forward recovery pending"}; ended by restore-serving so ${source.gatewayId} serves ${source.slug} again`,
            nextAttemptAt: CLEAR,
            waitingOn: CLEAR,
            queuedAt: CLEAR,
        }, { revision: current.moveRevision, status: ["pending"], startedAt: null });
    });
    deps.log(`[stranded-source] ended pending operation ${source.operationId} for uid=${source.uid} slug=${source.slug} before reopening ${source.gatewayId}`);
}
async function markSourceServing(deps, source) {
    const now = clock(deps);
    return deps.store.transaction({ label: "stranded-source.restore-serving" }, async (tx) => {
        const current = await inspectUnchanged(tx, source, now, "its ingress resumed");
        if (current.movePending)
            refuse([IN_FLIGHT, `operation ${source.operationId} is pending`]);
        const { sourceDraining } = current;
        const advanceEpoch = sourceDraining && current.sharedSource;
        await markAssignmentStateInTransaction(tx, {
            gatewayId: source.gatewayId,
            uid: source.uid,
            slug: source.slug,
            epoch: source.epoch,
            state: "serving",
            updatedByOperationId: source.operationId,
            expected: { state: "quiescing", updatedByOperationId: source.operationId, updatedAt: source.assignmentUpdatedAt },
            advanceEpoch,
        }, now);
        return { sourceDraining, newMoveEpoch: advanceEpoch ? source.epoch + 1 : null };
    });
}
function errorText(error) {
    return error instanceof Error ? error.message : String(error);
}
async function restoreSchedules(deps, { source, failedStep }, restore) {
    const { uid, slug, gatewayId, operationId, attemptStartedAt } = source;
    const unrestored = (reason) => {
        deps.log(`[stranded-source] ❌ the schedules operation ${operationId} took off ${gatewayId} were not restored for uid=${uid} slug=${slug}: ${reason}; ` +
            `the source is restored without them`);
        return false;
    };
    let restored;
    try {
        restored = await restore({ uid, operationId, gatewayId, slug, attemptStartedAt });
    }
    catch (error) {
        return unrestored(errorText(error));
    }
    if (restored === false)
        return unrestored("the gateway did not restore every schedule");
    if (restored === OUTCOME_UNKNOWN)
        return unrestored("the gateway's answer to the restore was lost");
    if (restored === "none" && failedStep === SOURCE_HELD_STEP) {
        deps.log(`[stranded-source] ⚠ operation ${operationId} failed at ${SOURCE_HELD_STEP} and stored no schedule transfer for uid=${uid} slug=${slug}; ` +
            `its schedule snapshot may have left schedules disabled on ${gatewayId}, and nothing records which`);
        return "unknown";
    }
    return restored;
}
async function resumeSourceIngress(deps, source) {
    const { uid, slug, gatewayId, operationId } = source;
    try {
        await deps.resumeSourceIngress({ operationId, gatewayId, slug });
    }
    catch (cause) {
        const failure = new StrandedSourceResumeFailed(source, cause);
        deps.log(`[stranded-source] ❌ ${failure.message}; uid=${uid} stays quiescing under operation ${operationId}`);
        throw failure;
    }
}
async function discardTargetCopy(deps, source) {
    const { uid, slug, operationId, targetGatewayId } = source;
    let discarded;
    try {
        discarded = await deps.discardTargetCopy({ operationId, gatewayId: targetGatewayId, slug });
    }
    catch (cause) {
        const failure = new StrandedSourceGatewayCallFailed({
            gatewayId: targetGatewayId, operationId, code: "target-discard-failed", cause,
            message: `the copy of ${slug} that operation ${operationId} staged on ${targetGatewayId} was not discarded: ${errorText(cause)}`,
        });
        deps.log(`[stranded-source] ❌ ${failure.message}; uid=${uid} stays quiescing under operation ${operationId}`);
        throw failure;
    }
    if (discarded.wasMounted) {
        deps.log(`[stranded-source] ⚠ ${targetGatewayId} still had ${slug} mounted under operation ${operationId}; the unmount removed it before the source reopens`);
    }
}
async function confirmTargetUnmounted(deps, source) {
    const { uid, slug, operationId, targetGatewayId } = source;
    await discardTargetCopy(deps, source);
    const runtime = await deps.store.transaction({ label: "stranded-source.read-target", readOnly: true }, (tx) => tx.fleetRegistry.get(targetGatewayId));
    const refusal = targetMountRefusal(runtime, slug, targetGatewayId, clock(deps));
    if (refusal !== null) {
        const [reasonCode, reason] = refusal;
        const message = `the target unmount of operation ${operationId} is not confirmed: ${reason}; ` +
            `the repair repeats the unmount and reopens the source once a current heartbeat from ${targetGatewayId} no longer lists ${slug}`;
        deps.log(`[stranded-source] ❌ ${message}; uid=${uid} stays quiescing under operation ${operationId}`);
        refuse([reasonCode, message]);
    }
    deps.log(`[stranded-source] confirmed ${targetGatewayId} no longer serves ${slug} after operation ${operationId} left its target unmount unconfirmed`);
}
async function readSourceHome(deps, source) {
    const { uid, slug, gatewayId, operationId } = source;
    try {
        return await deps.readSourceHome({ operationId, gatewayId, slug });
    }
    catch (cause) {
        const failure = new StrandedSourceResumeFailed(source, cause);
        deps.log(`[stranded-source] ❌ ${failure.message}; its home could not be read; uid=${uid} stays quiescing under operation ${operationId}`);
        throw failure;
    }
}
async function reopenAfterFinalCopy(deps, inspected) {
    const { source } = inspected;
    const { uid, slug, gatewayId, operationId } = source;
    const home = await readSourceHome(deps, source);
    if (home === "partial") {
        refuse([STATE_CHANGED, `${gatewayId} holds part of the home of ${slug} without the rest; it can neither resume nor mount it from durable state`]);
    }
    if (inspected.movePending)
        await endPendingMove(deps, source);
    await discardTargetCopy(deps, source);
    if (home === "absent") {
        deps.log(`[stranded-source] ${gatewayId} holds no home for uid=${uid} slug=${slug} after operation ${operationId}; ` +
            `no ingress to resume, the gateway mounts the user from durable state once it serves again`);
        return "remounts-from-durable-state";
    }
    await resumeSourceIngress(deps, source);
    return "resumed";
}
export async function restoreStrandedSourceServing(deps, expected) {
    const { uid, slug, gatewayId, operationId, targetGatewayId } = expected;
    const inspected = await inspect(deps.store, uid, clock(deps));
    const { source } = inspected;
    if (!isDeepStrictEqual(source, expected)) {
        refuse([STATE_CHANGED, `the quiescing assignment of ${uid} is no longer the one on ${gatewayId} left by operation ${operationId}`]);
    }
    let sourceIngress = "resumed";
    if (inspected.shape === SHARED_FINAL_COPY)
        sourceIngress = await reopenAfterFinalCopy(deps, inspected);
    else {
        if (inspected.targetUnmountUnconfirmed)
            await confirmTargetUnmounted(deps, source);
        await resumeSourceIngress(deps, source);
    }
    const schedulesRestored = await restoreSchedules(deps, inspected, sourceIngress === "resumed" ? deps.restoreSourceSchedules : deps.settleSchedulesWithoutHome);
    let sourceDraining;
    let newMoveEpoch;
    try {
        ({ sourceDraining, newMoveEpoch } = await markSourceServing(deps, source));
    }
    catch (error) {
        deps.log(`[stranded-source] ❌ source ingress on ${gatewayId} resumed but the assignment was not restored for uid=${uid} slug=${slug}: ${errorText(error)}`);
        throw error;
    }
    deps.log(`[stranded-source] restored serving for uid=${uid} slug=${slug} on ${gatewayId} after operation ${operationId} left it quiescing`);
    if (sourceDraining) {
        deps.log(`[stranded-source] ⚠ uid=${uid} slug=${slug} serves again on ${gatewayId}, which is draining; operation ${operationId} stays failed` +
            (newMoveEpoch === null
                ? `, so the user needs an operator move off ${gatewayId}`
                : `, and the assignment advances to epoch ${newMoveEpoch} so placement can enqueue a new move off ${gatewayId}`));
    }
    return {
        uid, slug, gatewayId, operationId, targetGatewayId, state: "serving", schedulesRestored, sourceDraining, newMoveEpoch,
        sourceIngress, endedPendingMove: inspected.movePending,
    };
}
export function strandedSourceRestoreOutcome(restored) {
    const { slug, gatewayId, schedulesRestored, sourceDraining, newMoveEpoch } = restored;
    const left = [
        ...(schedulesRestored === false ? ["its schedules were not restored"] : []),
        ...(schedulesRestored === "unknown" ? ["its schedules may be disabled there"] : []),
        ...(sourceDraining ? [newMoveEpoch === null
                ? "the gateway is draining and the user needs an operator move"
                : `the gateway is draining, and a new move off it can be enqueued at assignment epoch ${newMoveEpoch}`] : []),
    ];
    if (left.length === 0)
        return { outcome: "completed" };
    return {
        outcome: "partial",
        partialOutcome: {
            summary: `${slug} serves again on ${gatewayId}; ${left.join("; ")}`,
            details: { schedulesRestored, sourceDraining, newMoveEpoch },
        },
    };
}
const TARGET_IMPORT_MODES = ["keys", "pre", "final"];
function restoredBeforeAttempt(transfer, attemptStartedAt) {
    return transfer.restoredTo !== undefined && transfer.restoredAt !== undefined && transfer.restoredAt < attemptStartedAt;
}
export function strandedSourceGatewayCalls(deps) {
    const now = deps.now ?? Date.now;
    return {
        resumeSourceIngress: async ({ operationId, gatewayId, slug }) => {
            const client = await deps.clientFor(gatewayId);
            await client.resume({ migrationId: deps.migrationIdFor(operationId), gatewayId, slug });
        },
        restoreSourceSchedules: async ({ uid, operationId, gatewayId, slug, attemptStartedAt }) => {
            const migrationId = deps.migrationIdFor(operationId);
            const transfer = await deps.store.users.scheduleTransfers.get(uid, migrationId);
            if (transfer === null || restoredBeforeAttempt(transfer, attemptStartedAt))
                return "none";
            if (transfer.restoredTo !== undefined)
                return true;
            const client = await deps.clientFor(gatewayId);
            let answerLost = false;
            const schedules = (async (request) => {
                try {
                    return await client.schedules(request);
                }
                catch (error) {
                    answerLost = !(error instanceof MigrationRpcError);
                    throw error;
                }
            });
            const failures = await restoreScheduleTransfer({
                client: { ...client, schedules },
                log: deps.log,
                ...(deps.now ? { now: deps.now } : {}),
                readScheduleTransfer: async () => transfer,
                recordScheduleRestore: (id, restore) => deps.store.users.scheduleTransfers.patch(uid, id, restore),
            }, { migrationId, slug, gatewayId, doc: transfer });
            if (answerLost)
                return OUTCOME_UNKNOWN;
            return failures.length === 0;
        },
        readSourceHome: async ({ operationId, gatewayId, slug }) => {
            const client = await deps.clientFor(gatewayId);
            const migrationId = deps.migrationIdFor(operationId);
            const [keys, rest] = await Promise.all([
                client.listExportPaths({ migrationId, gatewayId, slug, mode: "keys" }),
                client.listExportPaths({ migrationId, gatewayId, slug, mode: "pre" }),
            ]);
            const holdsKey = keys.some((source) => source.path === `${SOURCE_KEYS_PATH_PREFIX}${slug}`);
            if (holdsKey && rest.length > 0)
                return "present";
            return !holdsKey && rest.length === 0 ? "absent" : "partial";
        },
        discardTargetCopy: async ({ operationId, gatewayId, slug }) => {
            const client = await deps.clientFor(gatewayId);
            const migrationId = deps.migrationIdFor(operationId);
            for (const mode of TARGET_IMPORT_MODES)
                await client.abortImport({ migrationId, gatewayId, slug, mode });
            const { unmounted } = await client.unmount({ migrationId, gatewayId, slug });
            return { wasMounted: unmounted };
        },
        settleSchedulesWithoutHome: async ({ uid, operationId, gatewayId, slug, attemptStartedAt }) => {
            const migrationId = deps.migrationIdFor(operationId);
            const transfer = await deps.store.users.scheduleTransfers.get(uid, migrationId);
            if (transfer === null || restoredBeforeAttempt(transfer, attemptStartedAt))
                return "none";
            if (transfer.restoredTo !== undefined)
                return true;
            if (transfer.records.length > 0) {
                deps.log(`[stranded-source] ❌ ${transfer.records.length} schedules of ${slug} held by ${migrationId} stay unrestored: ` +
                    `${gatewayId} holds no home for the user to restore them into`);
                return false;
            }
            await deps.store.users.scheduleTransfers.patch(uid, migrationId, scheduleRestoreRecord(gatewayId, now(), [], true));
            return true;
        },
    };
}
const RETRY_FENCE_KIND = "schedule-restore-retry";
function servingAssignment(uid, assignments) {
    const [serving] = assignments;
    if (assignments.length !== 1 || serving.state !== "serving") {
        const held = assignments.map((assignment) => assignment.state + " on " + assignment.gatewayId).join(", ") || "none";
        refuse([STATE_CHANGED, `user ${uid} does not serve from exactly one assignment; it holds ${held}`]);
    }
    return serving;
}
function failedMoveRefusal(operation, serving) {
    const { uid, gatewayId } = serving;
    const operationId = serving.updatedByOperationId ?? "no operation";
    if (operation === null)
        return [STATE_CHANGED, `the serving assignment of ${uid} on ${gatewayId} names ${operationId}, which is not in the journal`];
    return firstRefusal([
        [!movesUserOutOf(operation, serving), STATE_CHANGED,
            `operation ${operationId} that last wrote the serving assignment of ${uid} is not a user move of ${uid} out of ${gatewayId}`],
        [operation.status === "pending" || operation.status === "running", IN_FLIGHT, `operation ${operationId} is ${operation.status}`],
        [operation.status !== "failed", STATE_CHANGED, `operation ${operationId} is ${operation.status}, not failed`],
        [latestAttemptStartedAt(operation) === null, STATE_CHANGED,
            `operation ${operationId} records no start, so its schedule transfer cannot be matched to its latest attempt`],
    ]);
}
function servingUserRefusal(user, serving) {
    const { uid } = user;
    return firstRefusal([
        [user.gateway?.gatewayId !== serving.gatewayId, STATE_CHANGED,
            `user ${uid} is assigned to ${user.gateway?.gatewayId ?? "no gateway"}, not to ${serving.gatewayId} where it serves`],
        [user.slug !== serving.slug, STATE_CHANGED, `user ${uid} is ${user.slug ?? "unnamed"}, but its assignment on ${serving.gatewayId} is for ${serving.slug}`],
    ]);
}
function retryFenceOf(restoreFence) {
    const fence = restoreFence;
    if (fence?.kind !== RETRY_FENCE_KIND || typeof fence.auditId !== "string" || typeof fence.takenAt !== "number")
        return null;
    return fence;
}
function restoreFenceRefusal(user) {
    const { uid, fences: { restoreFence } } = user;
    if (restoreFence === undefined)
        return null;
    const retry = retryFenceOf(restoreFence);
    if (retry === null)
        return [STATE_CHANGED, `user ${uid} restore outcome is unresolved`];
    return [STATE_CHANGED,
        `schedule restore retry ${retry.auditId} holds the restore fence of ${uid} since ${retry.takenAt}, its outcome ${retry.outcome}; ` +
            `an operator must confirm the gateway finished restoring and release it with POST /users/${uid}/schedule-restore/release`];
}
function retryRefusal(user, serving, root, active) {
    const { uid } = user;
    return gatewayRefusal(root, serving, "its schedules cannot be restored") ?? firstRefusal([
        [!accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined }), ACCOUNT_NOT_ACTIVE,
            `user ${uid} account is ${user.accountLifecycle?.status ?? "not active"}; it is not served`],
        [user.fences.sourceTransferFence !== undefined, STATE_CHANGED, `user ${uid} source transfer outcome is unresolved`],
        [user.fences.migration !== undefined, STATE_CHANGED, `user ${uid} holds a migration fence`],
    ]) ?? restoreFenceRefusal(user) ?? inFlightRefusal(active, serving);
}
function transferStatus(transfer, attemptStartedAt) {
    if (transfer === null || restoredBeforeAttempt(transfer, attemptStartedAt))
        return "none";
    return transfer.restoredTo === undefined ? "unresolved" : "restored";
}
async function inspectServingSource(tx, uid) {
    const [user, assignments] = await Promise.all([tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid)]);
    if (user === null)
        refuse(["user-missing", `user ${uid} does not exist`]);
    const serving = servingAssignment(uid, assignments);
    const failedMoveId = serving.updatedByOperationId;
    const migrationId = `mig-${failedMoveId}`;
    const [operation, active, root, transfer] = await Promise.all([
        failedMoveId ? tx.journal.operations.get(failedMoveId) : null,
        tx.journal.operations.listByStatus(["pending", "running"]),
        tx.gateways.roots.get(serving.gatewayId),
        failedMoveId ? tx.users.scheduleTransfers.get(uid, migrationId) : null,
    ]);
    const refusal = failedMoveRefusal(operation, serving) ?? servingUserRefusal(user, serving);
    if (refusal !== null)
        refuse(refusal);
    const attemptStartedAt = latestAttemptStartedAt(operation);
    const status = transferStatus(transfer, attemptStartedAt);
    const current = status === "none" ? null : transfer;
    const retryFence = retryFenceOf(user.fences.restoreFence);
    return {
        recovery: {
            uid, slug: serving.slug, gatewayId: serving.gatewayId, epoch: serving.epoch, failedMoveId: failedMoveId, migrationId, attemptStartedAt,
            transfer: status,
            schedules: current?.records.length ?? 0,
            restoreAttemptedAt: current?.restoreAttemptedAt ?? null,
            restoreFailures: current?.restoreFailures ?? [],
            retryFence: retryFence === null ? null : { auditId: retryFence.auditId, takenAt: retryFence.takenAt, outcome: retryFence.outcome },
        },
        retryRefusal: retryRefusal(user, serving, root, active),
    };
}
function retryable({ recovery, retryRefusal: refusal }) {
    if (refusal !== null)
        refuse(refusal);
    if (recovery.transfer === "none") {
        refuse([TRANSFER_MISSING,
            `operation ${recovery.failedMoveId} stored no schedule transfer for its latest attempt; there is nothing to restore on ${recovery.gatewayId}`]);
    }
    return recovery;
}
export async function readScheduleRecovery(store, uid) {
    const read = await store.transaction({ label: "schedule-restore.read", readOnly: true }, (tx) => inspectServingSource(tx, uid));
    return read.recovery;
}
export async function readScheduleRestoreRetry(store, uid) {
    return retryable(await store.transaction({ label: "schedule-restore.read", readOnly: true }, (tx) => inspectServingSource(tx, uid)));
}
const SERVING_SOURCE_FIELDS = ["uid", "slug", "gatewayId", "epoch", "failedMoveId", "attemptStartedAt"];
async function takeRetryFence(deps, expected, auditId, now) {
    return deps.store.transaction({ label: "schedule-restore.take-fence" }, async (tx) => {
        const current = retryable(await inspectServingSource(tx, expected.uid));
        if (SERVING_SOURCE_FIELDS.some((field) => current[field] !== expected[field])) {
            refuse([STATE_CHANGED, `the serving assignment of ${expected.uid} is no longer the one on ${expected.gatewayId} left by operation ${expected.failedMoveId}`]);
        }
        if (current.transfer === "restored")
            return { current, fence: null };
        const { uid, gatewayId, failedMoveId } = current;
        const fence = { kind: RETRY_FENCE_KIND, auditId, uid, gatewayId, failedMoveId, takenAt: now, outcome: "pending" };
        await tx.users.records.setFence(uid, "restoreFence", { ...fence }, "absent");
        return { current, fence };
    });
}
async function settleRetryFence(deps, fence, next) {
    try {
        await deps.store.transaction({ label: "schedule-restore.settle-fence" }, async (tx) => {
            const user = await tx.users.records.get(fence.uid);
            if (!isDeepStrictEqual(user?.fences.restoreFence, { ...fence })) {
                throw new Error(`the restore fence of ${fence.uid} is no longer the one schedule restore retry ${fence.auditId} took`);
            }
            await tx.users.records.setFence(fence.uid, "restoreFence", next === null ? CLEAR : { ...next }, { ...fence });
        });
    }
    catch (error) {
        deps.log(`[stranded-source] ❌ schedule restore retry ${fence.auditId} did not settle the restore fence of uid=${fence.uid}: ${errorText(error)}`);
        throw error;
    }
}
async function restoreUnderFence(deps, current) {
    const { uid, slug, gatewayId, failedMoveId, attemptStartedAt } = current;
    const unrestored = (reason) => {
        deps.log(`[stranded-source] ❌ the schedules operation ${failedMoveId} took off ${gatewayId} are still not restored for uid=${uid} slug=${slug}: ${reason}`);
        return false;
    };
    try {
        const restored = await deps.restoreSourceSchedules({ uid, operationId: failedMoveId, gatewayId, slug, attemptStartedAt });
        if (restored === false)
            return unrestored("the gateway did not restore every schedule");
        if (restored !== OUTCOME_UNKNOWN) {
            deps.log(`[stranded-source] retried the schedule restore of operation ${failedMoveId} for uid=${uid} slug=${slug} on ${gatewayId}: ${restored}`);
        }
        return restored;
    }
    catch (error) {
        return unrestored(errorText(error));
    }
}
export async function retryScheduleRestore(deps, expected, auditId) {
    const now = deps.now ? deps.now() : Date.now();
    const { current, fence } = await takeRetryFence(deps, expected, auditId, now);
    const { uid, slug, gatewayId, failedMoveId } = current;
    const answer = { uid, slug, gatewayId, failedMoveId };
    if (fence === null)
        return { ...answer, schedulesRestored: true, alreadyRestored: true, fence: "none" };
    let restored = false;
    try {
        restored = await restoreUnderFence(deps, current);
    }
    finally {
        await settleRetryFence(deps, fence, restored === OUTCOME_UNKNOWN ? { ...fence, outcome: "unknown" } : null);
    }
    if (restored === OUTCOME_UNKNOWN) {
        deps.log(`[stranded-source] ⚠ the gateway's answer to the schedule restore of operation ${failedMoveId} on ${gatewayId} was lost; ` +
            `retry ${auditId} keeps the restore fence of uid=${uid} until an operator releases it`);
        return { ...answer, schedulesRestored: "unknown", alreadyRestored: false, fence: "held-outcome-unknown" };
    }
    return { ...answer, schedulesRestored: restored, alreadyRestored: false, fence: "released" };
}
export function scheduleRestoreRetryOutcome(retried) {
    const { slug, gatewayId, failedMoveId, schedulesRestored, fence } = retried;
    if (schedulesRestored === true)
        return { outcome: "completed" };
    if (schedulesRestored === "unknown") {
        return {
            outcome: "partial",
            partialOutcome: {
                summary: `the gateway's answer to the schedule restore of operation ${failedMoveId} on ${gatewayId} was lost for ${slug}; ` +
                    `the restore fence stays held until an operator releases it`,
                details: { schedulesRestored, fence },
            },
        };
    }
    const left = schedulesRestored === false ? "are still not restored" : "no longer have a schedule transfer to restore";
    return {
        outcome: "partial",
        partialOutcome: { summary: `the schedules operation ${failedMoveId} took off ${gatewayId} ${left} for ${slug}`, details: { schedulesRestored } },
    };
}
async function heldRetryFence(tx, uid, expectedAuditId) {
    const user = await tx.users.records.get(uid);
    if (user === null)
        refuse(["user-missing", `user ${uid} does not exist`]);
    const { restoreFence } = user.fences;
    if (restoreFence === undefined)
        refuse([STATE_CHANGED, `user ${uid} holds no restore fence`]);
    const fence = retryFenceOf(restoreFence);
    if (fence === null)
        refuse([STATE_CHANGED, `the restore fence of ${uid} is not held by a schedule restore retry`]);
    if (fence.auditId !== expectedAuditId) {
        refuse([STATE_CHANGED, `the restore fence of ${uid} is held by schedule restore retry ${fence.auditId}, not ${expectedAuditId}`]);
    }
    return fence;
}
export async function readScheduleRestoreRetryFence(store, uid, expectedAuditId) {
    const { auditId, takenAt, outcome, gatewayId, failedMoveId } = await store.transaction({ label: "schedule-restore.read-fence", readOnly: true }, (tx) => heldRetryFence(tx, uid, expectedAuditId));
    return { auditId, takenAt, outcome, gatewayId, failedMoveId };
}
export async function releaseScheduleRestoreRetryFence(deps, uid, expectedAuditId) {
    const fence = await deps.store.transaction({ label: "schedule-restore.release-fence" }, async (tx) => {
        const held = await heldRetryFence(tx, uid, expectedAuditId);
        await tx.users.records.setFence(uid, "restoreFence", CLEAR, { ...held });
        return held;
    });
    deps.log(`[stranded-source] an operator released the restore fence schedule restore retry ${fence.auditId} took on uid=${uid} at ${fence.takenAt}, ` +
        `its outcome ${fence.outcome}`);
    return { uid, releasedAuditId: fence.auditId, outcome: fence.outcome, takenAt: fence.takenAt };
}

import { resolveDefaultPlacementEligibility } from "@octogee/shared/types/orchestrator-placement";
import { hasFreshReadyKubernetesObservation, projectGatewayDesiredRootForGateway } from "@octogee/shared/types/gateway-releases";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { isolatedRuntimeMutationFenced } from "./gateway-retirement-claim.js";
import { readSharedGatewayAutoscalingConfigInStore } from "./shared-gateway-pool-read.js";
export const SHARED_GATEWAY_MIRROR = { gatewayProfile: "standard", controlUiEnabled: false };
const ELIGIBILITY_REFUSALS = {
    "not-admitted": ["user-not-admitted", "user is not admitted"],
    "account-not-interactive": ["account-not-interactive", "account is not interactive"],
    "provisioning-not-started": ["user-provisioning-not-started", "user provisioning has not started"],
    "builder-slug-missing": ["user-slug-missing", "user has no slug"],
};
function refused(reason, message) {
    return { kind: "refused", reason, message };
}
function userRefusal(user) {
    if (isolatedRuntimeMutationFenced(user)) {
        return user.fences.restoreFence !== undefined
            ? refused("restore-in-progress", "restore in progress for this user")
            : refused("source-transfer-in-progress", "source transfer in progress for this user");
    }
    if (user.fences.migration !== undefined) {
        return refused("migration-in-progress", `migration ${user.fences.migration.operationId ?? "(no operation id)"} is in progress for this user`);
    }
    const eligibility = resolveDefaultPlacementEligibility({
        admitted: user.admitted,
        accountLifecycle: user.accountLifecycle ?? undefined,
        provisioning: { status: user.provisioning.status, openclaw: { slug: user.slug ?? undefined } },
    });
    if (!eligibility.eligible) {
        if (eligibility.reason === "operator-managed")
            throw new Error("operator placement read an operator hold it does not pass");
        const [reason, message] = ELIGIBILITY_REFUSALS[eligibility.reason];
        return refused(reason, message);
    }
    return eligibility.slug;
}
async function sharedTargetRefusal(reader, gatewayId) {
    const stored = await reader.gateways.roots.get(gatewayId);
    if (stored === null)
        return refused("gateway-not-found", `gateway ${gatewayId} does not exist`);
    if (stored.desiredStatus === "retired")
        return refused("gateway-retired", `gateway ${gatewayId} is retired`);
    const { revision: _revision, ...record } = stored;
    const root = projectGatewayDesiredRootForGateway(record, gatewayId);
    if (root === null)
        return refused("gateway-root-invalid", `gateway ${gatewayId} has an invalid root`);
    if (root.gatewayClass !== "shared")
        return refused("gateway-not-shared", `gateway ${gatewayId} is isolated; only shared gateways take an assignment`);
    if (root.desiredStatus !== "running") {
        return refused("gateway-not-running", `gateway ${gatewayId} is ${root.desiredStatus}, not running`);
    }
    return null;
}
export async function planOperatorPlacement(reader, input) {
    const { uid, gatewayId } = input;
    const user = await reader.users.records.get(uid);
    if (user === null)
        return refused("user-not-found", `user ${uid} does not exist`);
    const targetRefusal = await sharedTargetRefusal(reader, gatewayId);
    if (targetRefusal !== null)
        return targetRefusal;
    const slug = userRefusal(user);
    if (typeof slug !== "string")
        return slug;
    const currentGatewayId = user.gateway?.gatewayId ?? null;
    const assignedGatewayIds = (await reader.gateways.assignments.listForUid(uid)).map((assignment) => assignment.gatewayId);
    const elsewhere = assignedGatewayIds.filter((assigned) => assigned !== gatewayId).sort();
    if (elsewhere.length > 0) {
        return refused("assigned-elsewhere", `user is assigned to ${elsewhere.join(", ")}; move them with migrate-customer`);
    }
    return {
        kind: "plan",
        uid,
        slug,
        gatewayId,
        currentGatewayId,
        assignmentPresent: assignedGatewayIds.includes(gatewayId),
        mirrorCurrent: currentGatewayId === gatewayId &&
            user.gateway?.gatewayProfile === SHARED_GATEWAY_MIRROR.gatewayProfile &&
            (user.gateway?.controlUiEnabled ?? false) === SHARED_GATEWAY_MIRROR.controlUiEnabled,
    };
}
export async function commitOperatorPlacement(store, input) {
    return store.transaction({ label: "operator-placement.assign" }, async (transaction) => {
        const plan = await planOperatorPlacement(transaction, input);
        if (plan.kind === "refused")
            return plan;
        if (plan.assignmentPresent && plan.mirrorCurrent)
            return { kind: "unchanged", plan };
        await transaction.users.records.setGatewayMirror(plan.uid, {
            gatewayId: plan.gatewayId,
            ...SHARED_GATEWAY_MIRROR,
        });
        if (plan.assignmentPresent)
            return { kind: "repaired", plan };
        await writeServingAssignment(transaction, plan, plan.currentGatewayId === plan.gatewayId ? "repair" : input.source, input.now);
        return { kind: "placed", plan };
    });
}
function canPlaceSignup(user, slug) {
    const lease = user.activationLease;
    const holdsNoComputer = lease === null || [
        lease.status === "parked", lease.targetGatewayId == null, lease.sourceGatewayId === undefined,
        lease.sourceAssignmentEpoch === undefined,
    ].every(Boolean);
    return [
        userRefusal(user) === slug, user.openclaw.managedBy !== "operator",
        Object.values(user.fences).every(value => value === undefined), holdsNoComputer,
    ].every(Boolean);
}
function acceptsFirstPlacement(root, runtime, now) {
    if (!runtime)
        return false;
    const { lastHeartbeatAt, configStatus } = runtime.heartbeat;
    return [
        root.gatewayClass === "shared", root.desiredStatus === "running", root.runtimeRestartFence === undefined,
        root.liveRelease !== null, root.liveRelease === root.desiredRelease, runtime.release === root.liveRelease,
        runtime.lifecycle === "serving", runtime.heartbeat.status === "ready", configStatus?.runtimeReady !== false,
        typeof lastHeartbeatAt === "number" && now >= lastHeartbeatAt && now - lastHeartbeatAt <= GATEWAY_UNREACHABLE_AFTER_MS,
        hasFreshReadyKubernetesObservation(runtime, now, GATEWAY_UNREACHABLE_AFTER_MS),
    ].every(Boolean);
}
async function initialTargetRefusal(tx, { gatewayId, expectedTargetUsersAtMost, now }) {
    const [root, runtime, assignments, active, pool] = await Promise.all([
        tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId), tx.gateways.assignments.list(gatewayId),
        tx.journal.operations.listByStatus(["pending", "running"]), readSharedGatewayAutoscalingConfigInStore(tx),
    ]);
    if (root === null)
        return refused("gateway-not-found", `gateway ${gatewayId} does not exist`);
    if (!acceptsFirstPlacement(root, runtime, now))
        return refused("gateway-not-ready", `gateway ${gatewayId} is not accepting first placements`);
    const users = new Set(assignments.map(assignment => assignment.uid));
    for (const operation of active) {
        if (operation.kind === "migrate-user" && operation.input.toGatewayId === gatewayId) {
            users.add(typeof operation.input.uid === "string" ? operation.input.uid : operation.id);
        }
    }
    if (users.size >= pool.buildersPerGateway)
        return refused("gateway-at-capacity", `gateway ${gatewayId} reached its assignment limit`);
    if (users.size > expectedTargetUsersAtMost)
        return refused("gateway-load-changed", `gateway ${gatewayId} load increased after selection`);
    return null;
}
async function writeServingAssignment(tx, { uid, slug, gatewayId }, source, now) {
    await tx.gateways.assignments.put({
        uid, slug, gatewayId, source, state: "serving", epoch: 0, createdAt: now, updatedAt: now, updatedByOperationId: null,
    });
}
export async function commitInitialPlacement(store, input) {
    const { uid, slug, gatewayId, now } = input;
    return store.transaction({ label: "initial-placement.assign" }, async (tx) => {
        const [user, assignments, operations, ownedGateways] = await Promise.all([
            tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
            tx.journal.operations.listForUid(uid, { statuses: ["pending", "running"] }), tx.gateways.roots.list({ ownerUid: uid }),
        ]);
        if (!user)
            return refused("user-not-found", `user ${uid} does not exist`);
        if (!canPlaceSignup(user, slug) || operations.length > 0 || ownedGateways.some(gateway => gateway.desiredStatus !== "retired")) {
            return refused("initial-placement-blocked", "user is not eligible for first placement");
        }
        const mirrored = user.gateway?.gatewayId;
        const [assignment] = assignments;
        const isReplay = assignment !== undefined && [
            mirrored === gatewayId, assignments.length === 1, assignment.gatewayId === gatewayId,
            assignment.slug === slug, assignment.source === "onboarding", assignment.state === "serving",
            assignment.epoch === 0, assignment.updatedByOperationId === null,
        ].every(Boolean);
        if (isReplay)
            return { kind: "already-assigned" };
        if (mirrored !== undefined || assignments.length > 0)
            return refused("assigned-elsewhere", "user already has placement authority");
        if (user.provisioning.status !== "in_progress")
            return refused("initial-placement-blocked", "user is not pending provisioning");
        const targetRefusal = await initialTargetRefusal(tx, input);
        if (targetRefusal)
            return targetRefusal;
        await tx.users.records.setGatewayMirror(uid, { gatewayId, ...SHARED_GATEWAY_MIRROR });
        await writeServingAssignment(tx, input, "onboarding", now);
        return { kind: "assigned" };
    });
}

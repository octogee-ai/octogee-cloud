import { resolveDefaultPlacementEligibility } from "@octogee/shared/types/orchestrator-placement";
import { hasFreshReadyKubernetesObservation, projectGatewayDesiredRootForGateway, type AssignmentSource } from "@octogee/shared/types/gateway-releases";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import { isolatedRuntimeMutationFenced } from "./gateway-retirement-claim.js";
import { readSharedGatewayAutoscalingConfigInStore } from "./shared-gateway-pool-read.js";
import type { FleetRegistryRecord, GatewayRoot } from "./platform-state/index.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import type { PlatformStateRepositories, PlatformStateStore, Stored } from "./platform-state/store.js";

export type OperatorPlacementRefusalReason =
  | "user-not-found"
  | "user-not-admitted"
  | "user-provisioning-not-started"
  | "user-slug-missing"
  | "account-not-interactive"
  | "restore-in-progress"
  | "source-transfer-in-progress"
  | "migration-in-progress"
  | "assigned-elsewhere"
  | "gateway-not-found"
  | "gateway-retired"
  | "gateway-root-invalid"
  | "gateway-not-shared"
  | "gateway-not-running"
  | "gateway-not-ready"
  | "gateway-at-capacity"
  | "gateway-load-changed"
  | "initial-placement-blocked"
  | "agent-store-cell-mismatch";

export interface OperatorPlacementRefusal {
  kind: "refused";
  reason: OperatorPlacementRefusalReason;
  message: string;
}

export interface OperatorPlacementPlan {
  kind: "plan";
  uid: string;
  slug: string;
  gatewayId: string;
  currentGatewayId: string | null;
  assignmentPresent: boolean;
  mirrorCurrent: boolean;
}

export type OperatorPlacementOutcome =
  | { kind: "placed"; plan: OperatorPlacementPlan }
  | { kind: "repaired"; plan: OperatorPlacementPlan }
  | { kind: "unchanged"; plan: OperatorPlacementPlan }
  | OperatorPlacementRefusal;

export const SHARED_GATEWAY_MIRROR = { gatewayProfile: "standard", controlUiEnabled: false } as const;

const ELIGIBILITY_REFUSALS = {
  "not-admitted": ["user-not-admitted", "user is not admitted"],
  "account-not-interactive": ["account-not-interactive", "account is not interactive"],
  "provisioning-not-started": ["user-provisioning-not-started", "user provisioning has not started"],
  "builder-slug-missing": ["user-slug-missing", "user has no slug"],
} as const satisfies Record<Exclude<EligibilityRefusal, "operator-managed">, readonly [OperatorPlacementRefusalReason, string]>;

type EligibilityRefusal = Extract<ReturnType<typeof resolveDefaultPlacementEligibility>, { eligible: false }>["reason"];

function refused(reason: OperatorPlacementRefusalReason, message: string): OperatorPlacementRefusal {
  return { kind: "refused", reason, message };
}

function userRefusal(user: Stored<PlatformUserRecord>): OperatorPlacementRefusal | string {
  if (isolatedRuntimeMutationFenced(user)) {
    return user.fences.restoreFence !== undefined
      ? refused("restore-in-progress", "restore in progress for this user")
      : refused("source-transfer-in-progress", "source transfer in progress for this user");
  }
  if (user.fences.migration !== undefined) {
    return refused(
      "migration-in-progress",
      `migration ${user.fences.migration.operationId ?? "(no operation id)"} is in progress for this user`,
    );
  }
  const eligibility = resolveDefaultPlacementEligibility({
    admitted: user.admitted,
    accountLifecycle: user.accountLifecycle ?? undefined,
    provisioning: { status: user.provisioning.status, openclaw: { slug: user.slug ?? undefined } },
  });
  if (!eligibility.eligible) {
    if (eligibility.reason === "operator-managed") throw new Error("operator placement read an operator hold it does not pass");
    const [reason, message] = ELIGIBILITY_REFUSALS[eligibility.reason];
    return refused(reason, message);
  }
  return eligibility.slug;
}

async function sharedTargetRefusal(
  reader: PlatformStateRepositories,
  gatewayId: string,
  user?: Stored<PlatformUserRecord>,
): Promise<OperatorPlacementRefusal | null> {
  const stored = await reader.gateways.roots.get(gatewayId);
  if (stored === null) return refused("gateway-not-found", `gateway ${gatewayId} does not exist`);
  if (stored.desiredStatus === "retired") return refused("gateway-retired", `gateway ${gatewayId} is retired`);
  const { revision: _revision, ...record } = stored;
  const root = projectGatewayDesiredRootForGateway(record, gatewayId);
  if (root === null) return refused("gateway-root-invalid", `gateway ${gatewayId} has an invalid root`);
  if (root.gatewayClass !== "shared") return refused("gateway-not-shared", `gateway ${gatewayId} is isolated; only shared gateways take an assignment`);
  if (root.desiredStatus !== "running") {
    return refused("gateway-not-running", `gateway ${gatewayId} is ${root.desiredStatus}, not running`);
  }
  if (user !== undefined && (user.agentStoreShardId != null || root.agentStoreShardId != null)) {
    const userShard = effectiveAgentStoreShardId(user.agentStoreShardId);
    const targetShard = effectiveAgentStoreShardId(root.agentStoreShardId);
    if (user.agentStoreShardId != null && userShard !== targetShard) {
      return refused("agent-store-cell-mismatch", `user ${user.uid} is pinned to ${userShard} but gateway ${gatewayId} is in ${targetShard}`);
    }
  }
  return null;
}

export async function planOperatorPlacement(
  reader: PlatformStateRepositories,
  input: { uid: string; gatewayId: string },
): Promise<OperatorPlacementPlan | OperatorPlacementRefusal> {
  const { uid, gatewayId } = input;
  const user = await reader.users.records.get(uid);
  if (user === null) return refused("user-not-found", `user ${uid} does not exist`);
  const targetRefusal = await sharedTargetRefusal(reader, gatewayId, user);
  if (targetRefusal !== null) return targetRefusal;
  const slug = userRefusal(user);
  if (typeof slug !== "string") return slug;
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

export async function commitOperatorPlacement(
  store: PlatformStateStore,
  input: { uid: string; gatewayId: string; source: AssignmentSource; now: number },
): Promise<OperatorPlacementOutcome> {
  return store.transaction({ label: "operator-placement.assign" }, async (transaction): Promise<OperatorPlacementOutcome> => {
    const plan = await planOperatorPlacement(transaction, input);
    if (plan.kind === "refused") return plan;
    if (plan.assignmentPresent && plan.mirrorCurrent) return { kind: "unchanged", plan };
    await transaction.users.records.setGatewayMirror(plan.uid, {
      gatewayId: plan.gatewayId,
      ...SHARED_GATEWAY_MIRROR,
    });
    if (plan.assignmentPresent) return { kind: "repaired", plan };
    await writeServingAssignment(transaction, plan, plan.currentGatewayId === plan.gatewayId ? "repair" : input.source, input.now);
    return { kind: "placed", plan };
  });
}

interface InitialPlacementRequest {
  uid: string;
  slug: string;
  gatewayId: string;
  expectedTargetUsersAtMost: number;
  now: number;
}

type InitialPlacementOutcome = { kind: "assigned" | "already-assigned" } | OperatorPlacementRefusal;

function canPlaceSignup(user: Stored<PlatformUserRecord>, slug: string): boolean {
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

function acceptsFirstPlacement(root: GatewayRoot, runtime: FleetRegistryRecord | null, now: number): boolean {
  if (!runtime) return false;
  const { lastHeartbeatAt, configStatus } = runtime.heartbeat;
  return [
    root.gatewayClass === "shared", root.desiredStatus === "running", root.runtimeRestartFence === undefined,
    root.liveRelease !== null, root.liveRelease === root.desiredRelease, runtime.release === root.liveRelease,
    runtime.lifecycle === "serving", runtime.heartbeat.status === "ready", configStatus?.runtimeReady !== false,
    typeof lastHeartbeatAt === "number" && now >= lastHeartbeatAt && now - lastHeartbeatAt <= GATEWAY_UNREACHABLE_AFTER_MS,
    hasFreshReadyKubernetesObservation(runtime, now, GATEWAY_UNREACHABLE_AFTER_MS),
  ].every(Boolean);
}

async function initialTargetRefusal(
  tx: PlatformStateRepositories,
  { gatewayId, expectedTargetUsersAtMost, now }: InitialPlacementRequest,
  user: Stored<PlatformUserRecord>,
): Promise<{ refusal: OperatorPlacementRefusal } | { targetShardId: string | null }> {
  const [root, runtime, assignments, active, pool] = await Promise.all([
    tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId), tx.gateways.assignments.list(gatewayId),
    tx.journal.operations.listByStatus(["pending", "running"]), readSharedGatewayAutoscalingConfigInStore(tx),
  ]);
  if (root === null) return { refusal: refused("gateway-not-found", `gateway ${gatewayId} does not exist`) };
  if (!acceptsFirstPlacement(root, runtime, now)) return { refusal: refused("gateway-not-ready", `gateway ${gatewayId} is not accepting first placements`) };
  const targetShardId = effectiveAgentStoreShardId(root.agentStoreShardId);
  if (user.agentStoreShardId != null) {
    const userShardId = effectiveAgentStoreShardId(user.agentStoreShardId);
    if (userShardId !== targetShardId) {
      return { refusal: refused("agent-store-cell-mismatch", `user ${user.uid} is pinned to ${userShardId} but gateway ${gatewayId} is in ${targetShardId}`) };
    }
  }
  const users = new Set(assignments.map(assignment => assignment.uid));
  for (const operation of active) {
    if (operation.kind === "migrate-user" && operation.input.toGatewayId === gatewayId) {
      users.add(typeof operation.input.uid === "string" ? operation.input.uid : operation.id);
    }
  }
  if (users.size >= pool.buildersPerGateway) return { refusal: refused("gateway-at-capacity", `gateway ${gatewayId} reached its assignment limit`) };
  if (users.size > expectedTargetUsersAtMost) return { refusal: refused("gateway-load-changed", `gateway ${gatewayId} load increased after selection`) };
  return { targetShardId: root.agentStoreShardId ?? null };
}

async function writeServingAssignment(
  tx: PlatformStateRepositories,
  { uid, slug, gatewayId }: Pick<InitialPlacementRequest, "uid" | "slug" | "gatewayId">,
  source: AssignmentSource,
  now: number,
): Promise<void> {
  await tx.gateways.assignments.put({
    uid, slug, gatewayId, source, state: "serving", epoch: 0, createdAt: now, updatedAt: now, updatedByOperationId: null,
  });
}

export async function commitInitialPlacement(store: PlatformStateStore, input: InitialPlacementRequest): Promise<InitialPlacementOutcome> {
  const { uid, slug, gatewayId, now } = input;
  return store.transaction({ label: "initial-placement.assign" }, async tx => {
    const [user, assignments, operations, ownedGateways] = await Promise.all([
      tx.users.records.get(uid), tx.gateways.assignments.listForUid(uid),
      tx.journal.operations.listForUid(uid, { statuses: ["pending", "running"] }), tx.gateways.roots.list({ ownerUid: uid }),
    ]);
    if (!user) return refused("user-not-found", `user ${uid} does not exist`);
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
    if (isReplay) return { kind: "already-assigned" };
    if (mirrored !== undefined || assignments.length > 0) return refused("assigned-elsewhere", "user already has placement authority");
    if (user.provisioning.status !== "in_progress") return refused("initial-placement-blocked", "user is not pending provisioning");
    const targetCheck = await initialTargetRefusal(tx, input, user);
    if ("refusal" in targetCheck) return targetCheck.refusal;
    if (user.agentStoreShardId == null && targetCheck.targetShardId != null) {
      await tx.users.records.patch(uid, { agentStoreShardId: targetCheck.targetShardId });
    }
    await tx.users.records.setGatewayMirror(uid, { gatewayId, ...SHARED_GATEWAY_MIRROR });
    await writeServingAssignment(tx, input, "onboarding", now);
    return { kind: "assigned" };
  });
}

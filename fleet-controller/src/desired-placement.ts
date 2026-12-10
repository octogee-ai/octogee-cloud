import type { Request, Response, Router } from "express";
import {
  FenceMismatchError,
  type ActivationLeaseFence,
  type FleetRegistryRecord,
  type GatewayAssignment,
  type GatewayRoot,
  type PlatformStateStore,
  type PlatformUserRecord,
  type Stored,
  type UserActivationLease,
  type UserFenceName,
} from "@octogee/core/platform-state";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { resolveGatewayClass } from "@octogee/shared/types/glm";
import { effectiveAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";

export type DesiredPlacementMode = "shared" | "isolated";

export interface DesiredPlacement {
  readonly desiredMode: DesiredPlacementMode;
  readonly sizingProfile: string | null;
  readonly generation: number;
  readonly updatedAt: number;
  readonly updatedBy: string;
}

export interface DesiredPlacementFailure {
  readonly code: string;
  readonly message: string;
  readonly gatewayId: string | null;
  readonly at: number;
  readonly revertedToGatewayId: string | null;
  readonly generation: number | null;
}

export type ObservedPlacementStatus =
  | "serving"
  | "provisioning"
  | "activating"
  | "reconciling"
  | "reverted"
  | "unassigned"
  | "failed";

export interface ObservedPlacement {
  readonly mode: DesiredPlacementMode | "unassigned";
  readonly gatewayId: string | null;
  readonly status: ObservedPlacementStatus;
  readonly lastFailure: DesiredPlacementFailure | null;
}

export interface DesiredPlacementView {
  readonly uid: string;
  readonly desired: DesiredPlacement | null;
  readonly observed: ObservedPlacement;
}

export interface RevertToSharedOptions {
  readonly actor?: string;
  readonly code?: string;
  readonly message?: string;
  readonly brokenGatewayId?: string | null;
  readonly recordFailure?: boolean;
}

export type RevertToSharedResult =
  | {
      readonly ok: true;
      readonly uid: string;
      readonly gatewayId: string;
      readonly epoch: number;
      readonly retiredGatewayIds: readonly string[];
      readonly clearedFences: readonly UserFenceName[];
      readonly failure: DesiredPlacementFailure | null;
      readonly observed: ObservedPlacement;
    }
  | {
      readonly ok: false;
      readonly error: "user_not_found" | "no_healthy_shared_gateway";
      readonly message: string;
    };

export interface DesiredPlacementReconcilerDeps {
  readonly store: PlatformStateStore;
  readonly now?: () => number;
  readonly unreachableAfterMs?: number;
  readonly activationTimeoutMs?: number;
  readonly provisionIsolatedGateway?: (input: {
    readonly uid: string;
    readonly slug: string;
    readonly sizingProfile: string | null;
    readonly generation: number;
  }) => Promise<{ readonly gatewayId: string }>;
  readonly log?: (msg: string) => void;
}

export type ReconcileDesiredPlacementResult =
  | { readonly action: "noop"; readonly reason: string; readonly observed: ObservedPlacement | null }
  | { readonly action: "converged"; readonly gatewayId: string; readonly observed: ObservedPlacement }
  | { readonly action: "waiting"; readonly gatewayId: string | null; readonly observed: ObservedPlacement }
  | { readonly action: "provisioning-isolated"; readonly gatewayId: string; readonly observed: ObservedPlacement }
  | { readonly action: "activated-isolated"; readonly gatewayId: string; readonly observed: ObservedPlacement }
  | {
      readonly action: "moved-to-shared";
      readonly gatewayId: string;
      readonly retiredGatewayIds: readonly string[];
      readonly observed: ObservedPlacement;
    }
  | {
      readonly action: "reverted-to-shared";
      readonly gatewayId: string;
      readonly retiredGatewayIds: readonly string[];
      readonly failure: DesiredPlacementFailure;
      readonly observed: ObservedPlacement;
    }
  | { readonly action: "stay-reverted"; readonly gatewayId: string | null; readonly observed: ObservedPlacement }
  | { readonly action: "revert-blocked"; readonly reason: string; readonly observed: ObservedPlacement };

const DEFAULT_ACTIVATION_TIMEOUT_MS = 5 * 60_000;
const DESIRED_PLACEMENT_LEASE_ID = "desired-placement";
const DESIRED_PLACEMENT_ACTOR = "fleet-controller:desired-placement";
const ALL_USER_FENCES: readonly UserFenceName[] = [
  "restoreFence",
  "sourceTransferFence",
  "computerRecovery",
  "migration",
  "pendingNativeSchedulerRetirement",
  "runtimeReset",
];

type PlatformStateTx = Parameters<Parameters<PlatformStateStore["transaction"]>[1]>[0];

function isPlainObject(value: unknown): value is Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) return false;
  const proto = Object.getPrototypeOf(value);
  return proto === Object.prototype || proto === null;
}

function gatewayClassOf(root: Pick<GatewayRoot, "gatewayClass" | "profile" | "imageProfile">): DesiredPlacementMode {
  return resolveGatewayClass({
    gatewayClass: root.gatewayClass ?? undefined,
    profile: root.profile ?? undefined,
    imageProfile: root.imageProfile ?? undefined,
  });
}

function leaseFenceFor(lease: UserActivationLease | null): ActivationLeaseFence {
  return lease === null
    ? { leaseId: null, generation: null }
    : { leaseId: lease.leaseId, generation: lease.generation };
}

export function readDesiredPlacement(user: Pick<PlatformUserRecord, "activationLease">): DesiredPlacement | null {
  const raw = user.activationLease?.desiredPlacement;
  if (!isPlainObject(raw)) return null;
  if (raw.desiredMode !== "shared" && raw.desiredMode !== "isolated") return null;
  if (typeof raw.generation !== "number" || !Number.isSafeInteger(raw.generation) || raw.generation < 1) return null;
  const sizingProfile = typeof raw.sizingProfile === "string" ? raw.sizingProfile : null;
  const updatedAt = typeof raw.updatedAt === "number" ? raw.updatedAt : 0;
  const updatedBy = typeof raw.updatedBy === "string" ? raw.updatedBy : "unknown";
  return {
    desiredMode: raw.desiredMode,
    sizingProfile,
    generation: raw.generation,
    updatedAt,
    updatedBy,
  };
}

export function readLastPlacementFailure(
  user: Pick<PlatformUserRecord, "activationLease">,
): DesiredPlacementFailure | null {
  const raw = user.activationLease?.lastFailure;
  if (!isPlainObject(raw)) return null;
  if (typeof raw.code !== "string" || typeof raw.message !== "string" || typeof raw.at !== "number") return null;
  return {
    code: raw.code,
    message: raw.message,
    gatewayId: typeof raw.gatewayId === "string" ? raw.gatewayId : null,
    at: raw.at,
    revertedToGatewayId: typeof raw.revertedToGatewayId === "string" ? raw.revertedToGatewayId : null,
    generation: typeof raw.generation === "number" ? raw.generation : null,
  };
}

function isRuntimeReady(
  runtime: FleetRegistryRecord | undefined,
  nowMs: number,
  unreachableAfterMs: number,
): boolean {
  if (!runtime) return false;
  if (runtime.lifecycle !== "serving") return false;
  if (runtime.heartbeat.status !== "ready") return false;
  const lastHb = runtime.heartbeat.lastHeartbeatAt;
  if (lastHb !== null && nowMs - lastHb > unreachableAfterMs) return false;
  return true;
}

function isRuntimeFailedOrUnreachable(
  runtime: FleetRegistryRecord | undefined,
  nowMs: number,
  unreachableAfterMs: number,
): { readonly failed: boolean; readonly reason: string } {
  if (!runtime) return { failed: false, reason: "" };
  if (runtime.lifecycle === "failed") {
    return { failed: true, reason: runtime.lastError.message ?? "isolated gateway runtime failed" };
  }
  if (runtime.heartbeat.status === "unreachable" || runtime.heartbeat.status === "error") {
    return { failed: true, reason: `isolated gateway heartbeat is ${runtime.heartbeat.status}` };
  }
  const lastHb = runtime.heartbeat.lastHeartbeatAt;
  if (lastHb !== null && nowMs - lastHb > unreachableAfterMs) {
    return { failed: true, reason: "isolated gateway heartbeat expired" };
  }
  return { failed: false, reason: "" };
}

export function selectHealthiestSharedGateway(input: {
  readonly roots: readonly Stored<GatewayRoot>[];
  readonly runtimes: readonly Stored<FleetRegistryRecord>[];
  readonly assignments: readonly Stored<GatewayAssignment>[];
  readonly now: number;
  readonly unreachableAfterMs?: number;
  readonly agentStoreShardId?: string | null;
}): Stored<GatewayRoot> | null {
  const unreachableAfterMs = input.unreachableAfterMs ?? GATEWAY_UNREACHABLE_AFTER_MS;
  const targetShardId = effectiveAgentStoreShardId(input.agentStoreShardId);
  const runtimesById = new Map(input.runtimes.map((runtime) => [runtime.gatewayId, runtime]));
  const loadByGateway = new Map<string, number>();
  for (const assignment of input.assignments) {
    loadByGateway.set(assignment.gatewayId, (loadByGateway.get(assignment.gatewayId) ?? 0) + 1);
  }

  const candidates = input.roots.filter((root) => {
    if (gatewayClassOf(root) !== "shared") return false;
    if (root.desiredStatus !== "running") return false;
    if (effectiveAgentStoreShardId(root.agentStoreShardId) !== targetShardId) return false;
    return isRuntimeReady(runtimesById.get(root.gatewayId), input.now, unreachableAfterMs);
  });

  if (candidates.length === 0) return null;

  candidates.sort((a, b) => {
    const loadDiff = (loadByGateway.get(a.gatewayId) ?? 0) - (loadByGateway.get(b.gatewayId) ?? 0);
    if (loadDiff !== 0) return loadDiff;
    return a.gatewayId.localeCompare(b.gatewayId);
  });

  return candidates[0];
}

function primaryAssignmentOf(assignments: readonly Stored<GatewayAssignment>[]): Stored<GatewayAssignment> | null {
  if (assignments.length === 0) return null;
  const sorted = [...assignments].sort((a, b) => {
    if (a.state === "serving" && b.state !== "serving") return -1;
    if (b.state === "serving" && a.state !== "serving") return 1;
    return b.epoch - a.epoch || b.updatedAt - a.updatedAt;
  });
  return sorted[0];
}

function resolveObservedMode(
  root: GatewayRoot | undefined,
  gatewayId: string | null,
  user: PlatformUserRecord,
): DesiredPlacementMode | "unassigned" {
  if (root !== undefined) return gatewayClassOf(root);
  if (gatewayId === null) return "unassigned";
  return user.gateway?.gatewayProfile === "isolated" ? "isolated" : "shared";
}

function isRevertedLease(
  leaseStatus: string | null,
  lastFailure: DesiredPlacementFailure | null,
  mode: DesiredPlacementMode | "unassigned",
  gatewayId: string | null,
): boolean {
  return (
    leaseStatus === "failed" &&
    lastFailure !== null &&
    mode === "shared" &&
    gatewayId !== null &&
    lastFailure.revertedToGatewayId === gatewayId
  );
}

function resolveUnassignedStatus(leaseStatus: string | null): ObservedPlacementStatus {
  if (leaseStatus === "provisioning") return "provisioning";
  if (leaseStatus === "requested") return "reconciling";
  return "unassigned";
}

function resolveTransitionStatus(leaseStatus: string | null): ObservedPlacementStatus {
  if (leaseStatus === "provisioning") return "provisioning";
  if (leaseStatus === "activating") return "activating";
  return "reconciling";
}

function resolveAssignedStatus(
  assignment: Stored<GatewayAssignment> | null,
  runtime: FleetRegistryRecord | undefined,
  now: number,
  unreachableAfterMs: number,
): ObservedPlacementStatus {
  const runtimeReady = runtime === undefined || isRuntimeReady(runtime, now, unreachableAfterMs);
  if (assignment?.state === "serving" && runtimeReady) return "serving";
  if (runtime !== undefined && isRuntimeFailedOrUnreachable(runtime, now, unreachableAfterMs).failed) {
    return "failed";
  }
  return "reconciling";
}

function deriveObservedPlacement(input: {
  readonly user: PlatformUserRecord;
  readonly assignments: readonly Stored<GatewayAssignment>[];
  readonly rootsById: ReadonlyMap<string, GatewayRoot>;
  readonly runtimesById: ReadonlyMap<string, FleetRegistryRecord>;
  readonly now: number;
  readonly unreachableAfterMs: number;
}): ObservedPlacement {
  const desired = readDesiredPlacement(input.user);
  const lastFailure = readLastPlacementFailure(input.user);
  const assignment = primaryAssignmentOf(input.assignments);
  const gatewayId = assignment?.gatewayId ?? input.user.gateway?.gatewayId ?? null;
  const root = gatewayId !== null ? input.rootsById.get(gatewayId) : undefined;
  const mode = resolveObservedMode(root, gatewayId, input.user);
  const leaseStatus = input.user.activationLease?.status ?? null;

  if (isRevertedLease(leaseStatus, lastFailure, mode, gatewayId)) {
    return { mode, gatewayId, status: "reverted", lastFailure };
  }
  if (leaseStatus === "failed") {
    return { mode, gatewayId, status: "failed", lastFailure };
  }
  if (gatewayId === null) {
    return { mode: "unassigned", gatewayId: null, status: resolveUnassignedStatus(leaseStatus), lastFailure };
  }
  if (desired !== null && desired.desiredMode !== mode) {
    return { mode, gatewayId, status: resolveTransitionStatus(leaseStatus), lastFailure };
  }
  const runtime = input.runtimesById.get(gatewayId);
  const status = resolveAssignedStatus(assignment, runtime, input.now, input.unreachableAfterMs);
  return { mode, gatewayId, status, lastFailure };
}

export async function readDesiredPlacementView(
  store: Pick<PlatformStateStore, "users" | "gateways" | "fleetRegistry">,
  uid: string,
  nowMs: number = Date.now(),
  unreachableAfterMs: number = GATEWAY_UNREACHABLE_AFTER_MS,
): Promise<DesiredPlacementView | null> {
  const user = await store.users.records.get(uid);
  if (user === null) return null;

  const [assignments, roots, runtimes] = await Promise.all([
    store.gateways.assignments.listForUid(uid),
    store.gateways.roots.list(),
    store.fleetRegistry.list(),
  ]);
  const rootsById = new Map(roots.map((root) => [root.gatewayId, root]));
  const runtimesById = new Map(runtimes.map((runtime) => [runtime.gatewayId, runtime]));

  return {
    uid,
    desired: readDesiredPlacement(user),
    observed: deriveObservedPlacement({
      user,
      assignments,
      rootsById,
      runtimesById,
      now: nowMs,
      unreachableAfterMs,
    }),
  };
}

function collectCandidateGatewayIds(
  brokenGatewayId: string | null | undefined,
  user: PlatformUserRecord,
  existingAssignments: readonly Stored<GatewayAssignment>[],
  targetSharedGatewayId: string,
): string[] {
  const leaseTarget = typeof user.activationLease?.targetGatewayId === "string" ? user.activationLease.targetGatewayId : null;
  const rawIds = [
    brokenGatewayId ?? null,
    user.gateway?.gatewayId ?? null,
    leaseTarget,
    ...existingAssignments.map((assignment) => assignment.gatewayId),
  ];
  return [...new Set(rawIds.filter((id): id is string => id !== null && id !== targetSharedGatewayId))];
}

function isRetirableUserIsolatedRoot(root: GatewayRoot | null, uid: string): boolean {
  return (
    root !== null &&
    gatewayClassOf(root) === "isolated" &&
    root.ownerUid === uid &&
    root.desiredStatus !== "retired"
  );
}

async function collectIsolatedGatewaysToRetire(
  tx: PlatformStateTx,
  uid: string,
  ownedIsolatedRoots: readonly Stored<GatewayRoot>[],
  candidateGatewayIds: readonly string[],
): Promise<string[]> {
  const isolatedToRetire = new Set<string>();
  for (const isoRoot of ownedIsolatedRoots) {
    if (isoRoot.desiredStatus !== "retired") isolatedToRetire.add(isoRoot.gatewayId);
  }
  for (const candidateId of candidateGatewayIds) {
    if (isolatedToRetire.has(candidateId)) continue;
    const candidateRoot = await tx.gateways.roots.get(candidateId);
    if (isRetirableUserIsolatedRoot(candidateRoot, uid)) {
      isolatedToRetire.add(candidateId);
    }
  }
  return [...isolatedToRetire].sort((a, b) => a.localeCompare(b));
}

async function retireGatewaysInTx(
  tx: PlatformStateTx,
  gatewayIds: readonly string[],
  nowMs: number,
  actor: string,
): Promise<void> {
  for (const gatewayId of gatewayIds) {
    await tx.gateways.roots.patch(gatewayId, {
      desiredStatus: "retired",
      updatedAt: nowMs,
      updatedBy: actor,
    });
  }
}

async function replaceUserAssignmentsInTx(
  tx: PlatformStateTx,
  params: {
    readonly uid: string;
    readonly slug: string;
    readonly targetGatewayId: string;
    readonly existingAssignments: readonly Stored<GatewayAssignment>[];
    readonly nextEpoch: number;
    readonly source: GatewayAssignment["source"];
    readonly nowMs: number;
  },
): Promise<void> {
  const { uid, slug, targetGatewayId, existingAssignments, nextEpoch, source, nowMs } = params;
  const existingTarget = existingAssignments.find((assignment) => assignment.gatewayId === targetGatewayId);
  for (const assignment of existingAssignments) {
    if (assignment.gatewayId !== targetGatewayId) {
      await tx.gateways.assignments.delete(assignment.gatewayId, uid);
    }
  }
  await tx.gateways.assignments.put({
    uid,
    slug,
    gatewayId: targetGatewayId,
    source,
    state: "serving",
    epoch: nextEpoch,
    createdAt: existingTarget?.createdAt ?? nowMs,
    updatedAt: nowMs,
    updatedByOperationId: null,
  });
}

async function clearUserFencesInTx(
  tx: PlatformStateTx,
  uid: string,
  user: PlatformUserRecord,
): Promise<UserFenceName[]> {
  const clearedFences: UserFenceName[] = [];
  for (const fenceName of ALL_USER_FENCES) {
    if (user.fences[fenceName] !== undefined) {
      await tx.users.records.setFence(uid, fenceName, { clear: true });
      clearedFences.push(fenceName);
    }
  }
  return clearedFences;
}

function buildRevertFailure(input: {
  readonly options: RevertToSharedOptions;
  readonly retiredGatewayIds: readonly string[];
  readonly targetSharedGatewayId: string;
  readonly existingDesired: DesiredPlacement | null;
  readonly user: PlatformUserRecord;
  readonly nowMs: number;
}): DesiredPlacementFailure {
  const { options, retiredGatewayIds, targetSharedGatewayId, existingDesired, user, nowMs } = input;
  return {
    code: options.code ?? "reverted_to_shared",
    message: options.message ?? "reverted user to shared gateway",
    gatewayId: options.brokenGatewayId ?? retiredGatewayIds[0] ?? null,
    at: nowMs,
    revertedToGatewayId: targetSharedGatewayId,
    generation: existingDesired?.generation ?? user.activationLease?.generation ?? null,
  };
}

function buildRevertLease(input: {
  readonly currentLease: UserActivationLease | null;
  readonly existingDesired: DesiredPlacement | null;
  readonly targetSharedGatewayId: string;
  readonly nextEpoch: number;
  readonly recordFailure: boolean;
  readonly failure: DesiredPlacementFailure | null;
}): UserActivationLease {
  const { currentLease, existingDesired, targetSharedGatewayId, nextEpoch, recordFailure, failure } = input;
  return {
    leaseId: currentLease?.leaseId ?? DESIRED_PLACEMENT_LEASE_ID,
    generation: existingDesired?.generation ?? currentLease?.generation ?? 1,
    status: recordFailure ? "failed" : "parked",
    targetGatewayId: null,
    sourceGatewayId: targetSharedGatewayId,
    sourceAssignmentEpoch: nextEpoch,
    ...(existingDesired !== null ? { desiredPlacement: existingDesired } : {}),
    lastFailure: failure,
  };
}

async function revertUserToSharedInTx(
  tx: PlatformStateTx,
  params: {
    readonly uid: string;
    readonly targetSharedGatewayId: string;
    readonly nowMs: number;
    readonly actor: string;
    readonly recordFailure: boolean;
    readonly options: RevertToSharedOptions;
  },
): Promise<{
  readonly epoch: number;
  readonly retiredGatewayIds: readonly string[];
  readonly clearedFences: readonly UserFenceName[];
  readonly failure: DesiredPlacementFailure | null;
} | null> {
  const { uid, targetSharedGatewayId, nowMs, actor, recordFailure, options } = params;
  const user = await tx.users.records.get(uid);
  if (user === null) return null;

  const [existingAssignments, ownedIsolatedRoots] = await Promise.all([
    tx.gateways.assignments.listForUid(uid),
    tx.gateways.roots.list({ gatewayClass: "isolated", ownerUid: uid }),
  ]);

  const nextEpoch = Math.max(0, ...existingAssignments.map((assignment) => assignment.epoch)) + 1;
  const slug = user.slug ?? existingAssignments[0]?.slug ?? uid;
  const candidateGatewayIds = collectCandidateGatewayIds(
    options.brokenGatewayId,
    user,
    existingAssignments,
    targetSharedGatewayId,
  );
  const retiredGatewayIds = await collectIsolatedGatewaysToRetire(tx, uid, ownedIsolatedRoots, candidateGatewayIds);
  await retireGatewaysInTx(tx, retiredGatewayIds, nowMs, actor);

  await replaceUserAssignmentsInTx(tx, {
    uid,
    slug,
    targetGatewayId: targetSharedGatewayId,
    existingAssignments,
    nextEpoch,
    source: "repair",
    nowMs,
  });

  await tx.users.records.setGatewayMirror(uid, {
    gatewayId: targetSharedGatewayId,
    gatewayAssignedAt: nowMs,
    gatewayProfile: "standard",
    controlUiEnabled: false,
  });

  const clearedFences = await clearUserFencesInTx(tx, uid, user);
  const existingDesired = readDesiredPlacement(user);
  const failure = recordFailure
    ? buildRevertFailure({
        options,
        retiredGatewayIds,
        targetSharedGatewayId,
        existingDesired,
        user,
        nowMs,
      })
    : null;

  const currentLease = user.activationLease;
  const nextLease = buildRevertLease({
    currentLease,
    existingDesired,
    targetSharedGatewayId,
    nextEpoch,
    recordFailure,
    failure,
  });
  await tx.users.records.setActivationLease(uid, nextLease, leaseFenceFor(currentLease));

  return { epoch: nextEpoch, retiredGatewayIds, clearedFences, failure };
}

export async function revertUserToShared(
  deps: Pick<DesiredPlacementReconcilerDeps, "store" | "now" | "unreachableAfterMs" | "log">,
  uid: string,
  options: RevertToSharedOptions = {},
): Promise<RevertToSharedResult> {
  const nowMs = (deps.now ?? Date.now)();
  const unreachableAfterMs = deps.unreachableAfterMs ?? GATEWAY_UNREACHABLE_AFTER_MS;
  const actor = options.actor ?? DESIRED_PLACEMENT_ACTOR;
  const recordFailure = options.recordFailure ?? true;

  const [user, roots, runtimes, allAssignments] = await Promise.all([
    deps.store.users.records.get(uid),
    deps.store.gateways.roots.list(),
    deps.store.fleetRegistry.list(),
    deps.store.gateways.assignments.listAll(),
  ]);

  const targetShared = selectHealthiestSharedGateway({
    roots,
    runtimes,
    assignments: allAssignments,
    now: nowMs,
    unreachableAfterMs,
    agentStoreShardId: user?.agentStoreShardId,
  });
  if (targetShared === null) {
    return {
      ok: false,
      error: "no_healthy_shared_gateway",
      message: "no healthy ready shared gateway is available",
    };
  }

  const txResult = await deps.store.transaction(
    { label: "desired-placement.revert-to-shared" },
    (tx) =>
      revertUserToSharedInTx(tx, {
        uid,
        targetSharedGatewayId: targetShared.gatewayId,
        nowMs,
        actor,
        recordFailure,
        options,
      }),
  );

  if (txResult === null) {
    return { ok: false, error: "user_not_found", message: `user ${uid} not found` };
  }

  deps.log?.(
    `[glm-controller] desired-placement revert-to-shared uid=${uid} gateway=${targetShared.gatewayId} epoch=${txResult.epoch} retired=${txResult.retiredGatewayIds.join(",") || "none"} clearedFences=${txResult.clearedFences.join(",") || "none"}`,
  );

  const view = await readDesiredPlacementView(deps.store, uid, nowMs, unreachableAfterMs);
  return {
    ok: true,
    uid,
    gatewayId: targetShared.gatewayId,
    epoch: txResult.epoch,
    retiredGatewayIds: txResult.retiredGatewayIds,
    clearedFences: txResult.clearedFences,
    failure: txResult.failure,
    observed: view?.observed ?? {
      mode: "shared",
      gatewayId: targetShared.gatewayId,
      status: recordFailure ? "reverted" : "serving",
      lastFailure: txResult.failure,
    },
  };
}

function buildActiveIsolatedLease(
  currentLease: UserActivationLease | null,
  desired: DesiredPlacement | null,
  isolatedGatewayId: string,
): UserActivationLease {
  return {
    leaseId: currentLease?.leaseId ?? DESIRED_PLACEMENT_LEASE_ID,
    generation: desired?.generation ?? currentLease?.generation ?? 1,
    status: "active",
    targetGatewayId: isolatedGatewayId,
    ...(currentLease?.sourceGatewayId ? { sourceGatewayId: currentLease.sourceGatewayId } : {}),
    ...(desired !== null ? { desiredPlacement: desired } : {}),
    lastFailure: null,
  };
}

async function activateUserOnIsolatedGateway(
  store: PlatformStateStore,
  uid: string,
  isolatedGatewayId: string,
  nowMs: number,
): Promise<void> {
  await store.transaction({ label: "desired-placement.activate-isolated" }, async (tx) => {
    const user = await tx.users.records.get(uid);
    if (user === null) return;
    const existingAssignments = await tx.gateways.assignments.listForUid(uid);
    const nextEpoch = Math.max(0, ...existingAssignments.map((assignment) => assignment.epoch)) + 1;
    const slug = user.slug ?? existingAssignments[0]?.slug ?? uid;

    await replaceUserAssignmentsInTx(tx, {
      uid,
      slug,
      targetGatewayId: isolatedGatewayId,
      existingAssignments,
      nextEpoch,
      source: "migrate-user",
      nowMs,
    });

    await tx.users.records.setGatewayMirror(uid, {
      gatewayId: isolatedGatewayId,
      gatewayAssignedAt: nowMs,
      gatewayProfile: "isolated",
      controlUiEnabled: true,
    });

    const desired = readDesiredPlacement(user);
    const currentLease = user.activationLease;
    const nextLease = buildActiveIsolatedLease(currentLease, desired, isolatedGatewayId);
    await tx.users.records.setActivationLease(uid, nextLease, leaseFenceFor(currentLease));
  });
}

interface ReconcileContext {
  readonly uid: string;
  readonly user: PlatformUserRecord;
  readonly desired: DesiredPlacement;
  readonly observed: ObservedPlacement;
  readonly primary: Stored<GatewayAssignment> | null;
  readonly rootsById: ReadonlyMap<string, Stored<GatewayRoot>>;
  readonly runtimesById: ReadonlyMap<string, Stored<FleetRegistryRecord>>;
  readonly ownedActiveIsolated: readonly Stored<GatewayRoot>[];
  readonly nowMs: number;
  readonly unreachableAfterMs: number;
  readonly activationTimeoutMs: number;
}

function isAlreadyServingHealthyShared(ctx: ReconcileContext): boolean {
  if (ctx.primary === null || ctx.primary.state !== "serving") return false;
  if (ctx.ownedActiveIsolated.length > 0) return false;
  if (!ALL_USER_FENCES.every((fence) => ctx.user.fences[fence] === undefined)) return false;

  const primaryRoot = ctx.rootsById.get(ctx.primary.gatewayId);
  if (primaryRoot === undefined || gatewayClassOf(primaryRoot) !== "shared" || primaryRoot.desiredStatus !== "running") {
    return false;
  }
  const primaryRuntime = ctx.runtimesById.get(ctx.primary.gatewayId);
  return isRuntimeReady(primaryRuntime, ctx.nowMs, ctx.unreachableAfterMs);
}

async function reconcileDesiredShared(
  deps: DesiredPlacementReconcilerDeps,
  ctx: ReconcileContext,
): Promise<ReconcileDesiredPlacementResult> {
  if (ctx.primary !== null && isAlreadyServingHealthyShared(ctx)) {
    return { action: "converged", gatewayId: ctx.primary.gatewayId, observed: ctx.observed };
  }

  const moved = await revertUserToShared(deps, ctx.uid, {
    actor: DESIRED_PLACEMENT_ACTOR,
    recordFailure: false,
  });
  if (!moved.ok) {
    return { action: "revert-blocked", reason: moved.error, observed: ctx.observed };
  }
  return {
    action: "moved-to-shared",
    gatewayId: moved.gatewayId,
    retiredGatewayIds: moved.retiredGatewayIds,
    observed: moved.observed,
  };
}

function isStayedReverted(ctx: ReconcileContext): boolean {
  const lastFailure = readLastPlacementFailure(ctx.user);
  return (
    ctx.user.activationLease?.status === "failed" &&
    lastFailure !== null &&
    lastFailure.generation === ctx.desired.generation &&
    ctx.observed.mode === "shared" &&
    ctx.observed.gatewayId !== null
  );
}

function findUsableIsolatedRoot(ctx: ReconcileContext): Stored<GatewayRoot> | null {
  const targetId = typeof ctx.user.activationLease?.targetGatewayId === "string"
    ? ctx.user.activationLease.targetGatewayId
    : null;
  const leaseRoot = targetId !== null ? ctx.rootsById.get(targetId) : undefined;
  const candidate = leaseRoot ?? ctx.ownedActiveIsolated[0] ?? null;
  if (candidate === null) return null;
  if (gatewayClassOf(candidate) !== "isolated" || candidate.desiredStatus === "retired") return null;
  return candidate;
}

async function revertWithFailure(
  deps: DesiredPlacementReconcilerDeps,
  ctx: ReconcileContext,
  input: { readonly code: string; readonly message: string; readonly brokenGatewayId: string | null },
): Promise<ReconcileDesiredPlacementResult> {
  const reverted = await revertUserToShared(deps, ctx.uid, {
    actor: DESIRED_PLACEMENT_ACTOR,
    code: input.code,
    message: input.message,
    brokenGatewayId: input.brokenGatewayId,
    recordFailure: true,
  });
  if (!reverted.ok) {
    return { action: "revert-blocked", reason: reverted.error, observed: ctx.observed };
  }
  return {
    action: "reverted-to-shared",
    gatewayId: reverted.gatewayId,
    retiredGatewayIds: reverted.retiredGatewayIds,
    failure: reverted.failure!,
    observed: reverted.observed,
  };
}

function isAlreadyConvergedOnIsolated(ctx: ReconcileContext, gatewayId: string): boolean {
  return (
    ctx.primary !== null &&
    ctx.primary.gatewayId === gatewayId &&
    ctx.primary.state === "serving" &&
    ctx.user.activationLease?.status === "active"
  );
}

async function reconcileExistingIsolatedGateway(
  deps: DesiredPlacementReconcilerDeps,
  ctx: ReconcileContext,
  usableIsolatedRoot: Stored<GatewayRoot>,
): Promise<ReconcileDesiredPlacementResult> {
  const runtime = ctx.runtimesById.get(usableIsolatedRoot.gatewayId);
  if (usableIsolatedRoot.desiredStatus === "running" && isRuntimeReady(runtime, ctx.nowMs, ctx.unreachableAfterMs)) {
    if (isAlreadyConvergedOnIsolated(ctx, usableIsolatedRoot.gatewayId)) {
      return { action: "converged", gatewayId: usableIsolatedRoot.gatewayId, observed: ctx.observed };
    }

    await activateUserOnIsolatedGateway(deps.store, ctx.uid, usableIsolatedRoot.gatewayId, ctx.nowMs);
    const nextView = await readDesiredPlacementView(deps.store, ctx.uid, ctx.nowMs, ctx.unreachableAfterMs);
    return {
      action: "activated-isolated",
      gatewayId: usableIsolatedRoot.gatewayId,
      observed: nextView?.observed ?? {
        mode: "isolated",
        gatewayId: usableIsolatedRoot.gatewayId,
        status: "serving",
        lastFailure: null,
      },
    };
  }

  const failureCheck = isRuntimeFailedOrUnreachable(runtime, ctx.nowMs, ctx.unreachableAfterMs);
  const timedOut = ctx.nowMs - ctx.desired.updatedAt > ctx.activationTimeoutMs;
  if (failureCheck.failed || timedOut) {
    return revertWithFailure(deps, ctx, {
      code: failureCheck.failed ? "isolated_gateway_unhealthy" : "isolated_gateway_timeout",
      message: failureCheck.failed
        ? failureCheck.reason
        : `isolated gateway ${usableIsolatedRoot.gatewayId} did not become ready within ${ctx.activationTimeoutMs}ms`,
      brokenGatewayId: usableIsolatedRoot.gatewayId,
    });
  }

  return { action: "waiting", gatewayId: usableIsolatedRoot.gatewayId, observed: ctx.observed };
}

async function recordProvisioningLease(
  store: PlatformStateStore,
  uid: string,
  desired: DesiredPlacement,
  gatewayId: string,
): Promise<void> {
  await store.transaction({ label: "desired-placement.record-provisioning" }, async (tx) => {
    const freshUser = await tx.users.records.get(uid);
    if (freshUser === null) return;
    const freshLease = freshUser.activationLease;
    const nextLease: UserActivationLease = {
      leaseId: freshLease?.leaseId ?? DESIRED_PLACEMENT_LEASE_ID,
      generation: desired.generation,
      status: "provisioning",
      targetGatewayId: gatewayId,
      ...(freshLease?.sourceGatewayId ? { sourceGatewayId: freshLease.sourceGatewayId } : {}),
      desiredPlacement: desired,
      lastFailure: null,
    };
    await tx.users.records.setActivationLease(uid, nextLease, leaseFenceFor(freshLease));
  });
}

async function provisionIsolatedAndRecord(
  deps: DesiredPlacementReconcilerDeps,
  ctx: ReconcileContext,
): Promise<ReconcileDesiredPlacementResult> {
  if (!deps.provisionIsolatedGateway) {
    return { action: "waiting", gatewayId: null, observed: ctx.observed };
  }

  const slug = ctx.user.slug ?? ctx.primary?.slug ?? ctx.uid;
  try {
    const provisioned = await deps.provisionIsolatedGateway({
      uid: ctx.uid,
      slug,
      sizingProfile: ctx.desired.sizingProfile,
      generation: ctx.desired.generation,
    });
    await recordProvisioningLease(deps.store, ctx.uid, ctx.desired, provisioned.gatewayId);
    const nextView = await readDesiredPlacementView(deps.store, ctx.uid, ctx.nowMs, ctx.unreachableAfterMs);
    return {
      action: "provisioning-isolated",
      gatewayId: provisioned.gatewayId,
      observed: nextView?.observed ?? ctx.observed,
    };
  } catch (error) {
    const message = error instanceof Error ? error.message : String(error);
    return revertWithFailure(deps, ctx, {
      code: "isolated_provision_failed",
      message,
      brokenGatewayId: null,
    });
  }
}

async function reconcileDesiredIsolated(
  deps: DesiredPlacementReconcilerDeps,
  ctx: ReconcileContext,
): Promise<ReconcileDesiredPlacementResult> {
  if (isStayedReverted(ctx)) {
    return { action: "stay-reverted", gatewayId: ctx.observed.gatewayId, observed: ctx.observed };
  }

  const usableIsolatedRoot = findUsableIsolatedRoot(ctx);
  if (usableIsolatedRoot !== null) {
    return reconcileExistingIsolatedGateway(deps, ctx, usableIsolatedRoot);
  }

  if (ctx.nowMs - ctx.desired.updatedAt > ctx.activationTimeoutMs) {
    return revertWithFailure(deps, ctx, {
      code: "isolated_gateway_timeout",
      message: `isolated gateway was not provisioned within ${ctx.activationTimeoutMs}ms`,
      brokenGatewayId: null,
    });
  }

  return provisionIsolatedAndRecord(deps, ctx);
}

export async function reconcileDesiredPlacement(
  deps: DesiredPlacementReconcilerDeps,
  uid: string,
): Promise<ReconcileDesiredPlacementResult> {
  const nowMs = (deps.now ?? Date.now)();
  const unreachableAfterMs = deps.unreachableAfterMs ?? GATEWAY_UNREACHABLE_AFTER_MS;
  const activationTimeoutMs = deps.activationTimeoutMs ?? DEFAULT_ACTIVATION_TIMEOUT_MS;

  const user = await deps.store.users.records.get(uid);
  if (user === null) {
    return { action: "noop", reason: "user_not_found", observed: null };
  }

  const [assignments, roots, runtimes] = await Promise.all([
    deps.store.gateways.assignments.listForUid(uid),
    deps.store.gateways.roots.list(),
    deps.store.fleetRegistry.list(),
  ]);
  const rootsById = new Map(roots.map((root) => [root.gatewayId, root]));
  const runtimesById = new Map(runtimes.map((runtime) => [runtime.gatewayId, runtime]));
  const observed = deriveObservedPlacement({
    user,
    assignments,
    rootsById,
    runtimesById,
    now: nowMs,
    unreachableAfterMs,
  });

  const desired = readDesiredPlacement(user);
  if (desired === null) {
    return { action: "noop", reason: "no_desired_placement", observed };
  }

  const ctx: ReconcileContext = {
    uid,
    user,
    desired,
    observed,
    primary: primaryAssignmentOf(assignments),
    rootsById,
    runtimesById,
    ownedActiveIsolated: roots.filter(
      (root) => gatewayClassOf(root) === "isolated" && root.ownerUid === uid && root.desiredStatus !== "retired",
    ),
    nowMs,
    unreachableAfterMs,
    activationTimeoutMs,
  };

  if (desired.desiredMode === "shared") {
    return reconcileDesiredShared(deps, ctx);
  }
  return reconcileDesiredIsolated(deps, ctx);
}

interface ParsedDesiredPlacementBody {
  readonly desiredMode: DesiredPlacementMode;
  readonly sizingProfile: string | null;
  readonly generation: number;
}

function parseDesiredPlacementBody(
  body: unknown,
): { ok: true; value: ParsedDesiredPlacementBody } | { ok: false; message: string } {
  if (!isPlainObject(body)) {
    return { ok: false, message: "request body must be a JSON object" };
  }
  if (body.desiredMode !== "shared" && body.desiredMode !== "isolated") {
    return { ok: false, message: 'desiredMode must be "shared" or "isolated"' };
  }
  if (typeof body.generation !== "number" || !Number.isSafeInteger(body.generation) || body.generation < 1) {
    return { ok: false, message: "generation must be a positive integer" };
  }
  let sizingProfile: string | null = null;
  if (body.sizingProfile !== undefined && body.sizingProfile !== null) {
    if (typeof body.sizingProfile !== "string" || body.sizingProfile.trim() === "") {
      return { ok: false, message: "sizingProfile must be a non-empty string or null" };
    }
    sizingProfile = body.sizingProfile.trim();
  }
  return {
    ok: true,
    value: {
      desiredMode: body.desiredMode,
      sizingProfile,
      generation: body.generation,
    },
  };
}

export interface AdminDesiredPlacementRouterDeps {
  readonly store: PlatformStateStore;
  readonly now?: () => number;
  readonly unreachableAfterMs?: number;
  readonly log?: (msg: string) => void;
}

export function addAdminDesiredPlacementRoutes(
  router: Router,
  deps: AdminDesiredPlacementRouterDeps,
): void {
  const now = deps.now ?? Date.now;
  const unreachableAfterMs = deps.unreachableAfterMs ?? GATEWAY_UNREACHABLE_AFTER_MS;

  router.get("/users/:uid/desired-placement", async (req: Request, res: Response, next) => {
    try {
      const uid = String(req.params.uid ?? "").trim();
      if (uid === "") {
        res.status(400).json({ error: "invalid_request", message: "uid is required" });
        return;
      }
      const view = await readDesiredPlacementView(deps.store, uid, now(), unreachableAfterMs);
      if (view === null) {
        res.status(404).json({ error: "user_not_found", uid });
        return;
      }
      res.status(200).json(view);
    } catch (error) {
      next(error);
    }
  });

  router.put("/users/:uid/desired-placement", async (req: Request, res: Response, next) => {
    try {
      const uid = String(req.params.uid ?? "").trim();
      if (uid === "") {
        res.status(400).json({ error: "invalid_request", message: "uid is required" });
        return;
      }
      const parsed = parseDesiredPlacementBody(req.body);
      if (!parsed.ok) {
        res.status(400).json({ error: "invalid_request", message: parsed.message });
        return;
      }

      const { desiredMode, sizingProfile, generation } = parsed.value;
      const actor = req.uid ?? "admin";
      const at = now();

      type PutOutcome =
        | { readonly kind: "not-found" }
        | { readonly kind: "stale"; readonly currentGeneration: number }
        | { readonly kind: "conflict-same-generation"; readonly currentGeneration: number }
        | { readonly kind: "idempotent"; readonly desired: DesiredPlacement }
        | { readonly kind: "accepted"; readonly desired: DesiredPlacement };

      let outcome: PutOutcome;
      try {
        outcome = await deps.store.transaction({ label: "admin.users.desired-placement.put" }, async (tx) => {
          const user = await tx.users.records.get(uid);
          if (user === null) return { kind: "not-found" };

          const existing = readDesiredPlacement(user);
          if (existing !== null) {
            if (generation < existing.generation) {
              return { kind: "stale", currentGeneration: existing.generation };
            }
            if (generation === existing.generation) {
              if (existing.desiredMode === desiredMode && existing.sizingProfile === sizingProfile) {
                return { kind: "idempotent", desired: existing };
              }
              return { kind: "conflict-same-generation", currentGeneration: existing.generation };
            }
          }

          const nextDesired: DesiredPlacement = {
            desiredMode,
            sizingProfile,
            generation,
            updatedAt: at,
            updatedBy: actor,
          };

          const currentLease = user.activationLease;
          const nextLease: UserActivationLease = {
            leaseId: currentLease?.leaseId ?? DESIRED_PLACEMENT_LEASE_ID,
            generation,
            status: desiredMode === "isolated" ? "requested" : "parked",
            ...(currentLease?.targetGatewayId !== undefined ? { targetGatewayId: currentLease.targetGatewayId } : {}),
            ...(currentLease?.sourceGatewayId !== undefined ? { sourceGatewayId: currentLease.sourceGatewayId } : {}),
            desiredPlacement: nextDesired,
            lastFailure: null,
          };
          await tx.users.records.setActivationLease(uid, nextLease, leaseFenceFor(currentLease));
          return { kind: "accepted", desired: nextDesired };
        });
      } catch (error) {
        if (error instanceof FenceMismatchError) {
          res.status(409).json({
            error: "precondition-failed",
            message: "concurrent desired-placement update conflicted",
          });
          return;
        }
        throw error;
      }

      if (outcome.kind === "not-found") {
        res.status(404).json({ error: "user_not_found", uid });
        return;
      }
      if (outcome.kind === "stale") {
        res.status(409).json({
          error: "precondition-failed",
          message: `stale generation ${generation}; current generation is ${outcome.currentGeneration}`,
          currentGeneration: outcome.currentGeneration,
          requestedGeneration: generation,
        });
        return;
      }
      if (outcome.kind === "conflict-same-generation") {
        res.status(409).json({
          error: "precondition-failed",
          message: `generation ${generation} already committed with a different placement spec`,
          currentGeneration: outcome.currentGeneration,
          requestedGeneration: generation,
        });
        return;
      }

      const view = await readDesiredPlacementView(deps.store, uid, at, unreachableAfterMs);
      const status = outcome.kind === "idempotent" ? 200 : 202;
      deps.log?.(
        `[glm-controller] desired-placement put uid=${uid} mode=${desiredMode} generation=${generation} status=${status}`,
      );
      res.status(status).json(
        view ?? {
          uid,
          desired: outcome.desired,
          observed: { mode: "unassigned", gatewayId: null, status: "unassigned", lastFailure: null },
        },
      );
    } catch (error) {
      next(error);
    }
  });

  router.post("/users/:uid/revert-to-shared", async (req: Request, res: Response, next) => {
    try {
      const uid = String(req.params.uid ?? "").trim();
      if (uid === "") {
        res.status(400).json({ error: "invalid_request", message: "uid is required" });
        return;
      }
      const body = isPlainObject(req.body) ? req.body : {};
      const code = typeof body.code === "string" && body.code.trim() !== "" ? body.code.trim() : "operator_revert_to_shared";
      const message =
        typeof body.reason === "string" && body.reason.trim() !== ""
          ? body.reason.trim()
          : "operator triggered revert-to-shared";
      const actor = req.uid ?? "admin";

      const result = await revertUserToShared(deps, uid, {
        actor,
        code,
        message,
        recordFailure: true,
      });
      if (!result.ok) {
        const status = result.error === "user_not_found" ? 404 : 503;
        res.status(status).json({ error: result.error, message: result.message });
        return;
      }
      res.status(200).json({
        uid: result.uid,
        gatewayId: result.gatewayId,
        epoch: result.epoch,
        retiredGatewayIds: result.retiredGatewayIds,
        clearedFences: result.clearedFences,
        failure: result.failure,
        observed: result.observed,
      });
    } catch (error) {
      next(error);
    }
  });
}

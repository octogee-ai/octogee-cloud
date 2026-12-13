import { builderHasPreparedRebuildDestination } from "../environment-builder-rollout.js";
import { planReturnedHomeArchive, type ParkedHomeArchiveGrant } from "../parked-home-archive.js";
import { randomUUID } from "node:crypto";
import { planRestoredHomeBackupRelease } from "./home-backup-release.js";
import { accountAllowsInteractiveAccess } from "@octogee/shared/types/account-lifecycle";
import {
  builderActivateOperationId,
  builderReturnOperationId,
  placementRetireOperationId,
} from "@octogee/shared/types/isolated-operation-ids";
import type { PlacementReceipt, PlacementReceiptKind } from "@octogee/shared/types/placement-receipts";
import { isolatedSizingTier, type GatewaySizingProfile } from "@octogee/shared/types/sizing-profile";
import { withCurrentSizingKey } from "../sizing-key.js";
import type { PlatformStateTransaction } from "../platform-state/store.js";
import type { GatewayAssignment } from "../platform-state/gateways.js";
import type { PlatformUserRecord, UserActivationLease } from "../platform-state/users.js";
import {
  ISOLATED_GATEWAY_LIFECYCLE_ACTOR,
  IsolatedGatewayFenceError,
  checkPlacementOwner,
  fieldMap,
  readMillis,
  type AdvanceActivationLeaseInput,
  type CompleteActivationLeaseInput,
  type FailActivationLeaseInput,
  type IsolatedLifecycleDeps,
  type LifecycleMode,
  type SizingKeyTransitionInput,
  assertActivationSourceRecoveryReleased,
} from "./inputs.js";

export function userAllowsInteractiveAccess(user: PlatformUserRecord): boolean {
  return accountAllowsInteractiveAccess({ accountLifecycle: user.accountLifecycle ?? undefined });
}

export function exactLeaseFence(lease: UserActivationLease, status: UserActivationLease["status"][]) {
  return { leaseId: lease.leaseId, generation: lease.generation, status };
}

function activationSnapshotText(value: unknown): string | undefined {
  return typeof value === "string" && value.trim() ? value.trim() : undefined;
}

export function withActivationRequestSnapshot(
  lease: UserActivationLease,
  builderSlug: string | null,
  acceptedAt?: number,
): UserActivationLease {
  const metadata = fieldMap(lease.metadata);
  const snapshot = {
    builderSlug: lease.builderSlug ?? builderSlug,
    cause: lease.cause ?? activationSnapshotText(metadata?.cause) ?? activationSnapshotText(lease.reason),
    eventKey: lease.eventKey ?? activationSnapshotText(metadata?.eventKey),
    requestedBy: lease.requestedBy ?? activationSnapshotText(metadata?.createdBy),
    requestedAt: readMillis(lease.requestedAt) ?? acceptedAt ?? readMillis(metadata?.observedAt),
  };
  return { ...lease, ...Object.fromEntries(Object.entries(snapshot).filter(([, value]) => value != null)) };
}

function activationLeaseTransitionPatch(
  request: AdvanceActivationLeaseInput,
  now: number,
): Record<string, unknown> {
  if (request.toStatus === "activating") {
    return {
      activationOperationId: request.operationId,
      activatingAt: now,
    };
  }
  if (request.toStatus === "returning") {
    return {
      returnOperationId: request.operationId,
      returningAt: now,
    };
  }
  return { activeAt: now };
}

export function canonicalAdvanceOperationId(
  lease: UserActivationLease,
  toStatus: AdvanceActivationLeaseInput["toStatus"],
): string | undefined {
  if (toStatus === "active" || typeof lease.targetGatewayId !== "string") return undefined;
  return toStatus === "activating"
    ? builderActivateOperationId(lease.targetGatewayId, lease.generation)
    : builderReturnOperationId(lease.targetGatewayId, lease.generation);
}

function withCanonicalOperationId(lease: UserActivationLease, request: AdvanceActivationLeaseInput): AdvanceActivationLeaseInput {
  if (request.operationId !== undefined) return request;
  const operationId = canonicalAdvanceOperationId(lease, request.toStatus);
  return operationId === undefined ? request : { ...request, operationId };
}

export function nextActivationLease(
  lease: UserActivationLease,
  request: AdvanceActivationLeaseInput,
  now: number,
): UserActivationLease | null {
  if (
    lease.leaseId !== request.leaseId ||
    lease.generation !== request.generation ||
    lease.status !== request.fromStatus
  ) {
    return null;
  }
  if (request.toStatus === "activating" && !request.operationId) return null;
  if (request.toStatus === "returning" && !request.operationId) return null;
  return {
    ...lease,
    status: request.toStatus,
    ...activationLeaseTransitionPatch(request, now),
  };
}

export function activationLeaseAdvanceAlreadyApplied(
  lease: UserActivationLease,
  request: AdvanceActivationLeaseInput,
): boolean {
  if (
    lease.leaseId !== request.leaseId ||
    lease.generation !== request.generation ||
    lease.status !== request.toStatus
  ) {
    return false;
  }
  if (request.toStatus === "activating") {
    return lease.activationOperationId === request.operationId;
  }
  if (request.toStatus === "returning") {
    return lease.returnOperationId === request.operationId;
  }
  return true;
}

const ISOLATED_RUNTIME_DEMAND_CAUSES = new Set([
  "run-start",
  "chat",
  "scheduled",
  "manual",
]);

function parkedActivationLease(
  lease: UserActivationLease,
  now: number,
  error?: { code: string; message: string },
): UserActivationLease {
  return {
    ...lease,
    status: "parked",
    parkedAt: now,
    ...(error
      ? {
          lastError: {
            at: now,
            ...error,
          },
        }
      : {}),
  };
}

function returningLeaseCanComplete(lease: UserActivationLease): boolean {
  return [
    lease.status === "returning",
    typeof lease.leaseId === "string",
    Number.isSafeInteger(lease.generation),
  ].every(Boolean);
}

function pendingDemandIdentity(pending: Record<string, unknown>): {
  eventKey: string | null;
  cause: string | null;
  observedAt: number | null;
} {
  let eventKey: string | null = null;
  if (typeof pending.eventKey === "string" && pending.eventKey.length > 0) {
    eventKey = pending.eventKey;
  }
  let cause: string | null = null;
  if (typeof pending.cause === "string" && ISOLATED_RUNTIME_DEMAND_CAUSES.has(pending.cause)) {
    cause = pending.cause;
  }
  return {
    eventKey,
    cause,
    observedAt: readMillis(pending.observedAt),
  };
}

// Completion consumes one wake and resolves its source from the new serving assignment.
export function pendingReturnDemand(
  lease: UserActivationLease,
  extras: Record<string, unknown>,
  fallbackTime: number,
): Record<string, unknown> | null {
  const metadata = fieldMap(extras.metadata);
  const { eventKey, cause, observedAt } = pendingDemandIdentity({
    eventKey: activationSnapshotText(metadata?.eventKey),
    cause: activationSnapshotText(metadata?.cause) ?? activationSnapshotText(extras.reason),
    observedAt: metadata?.observedAt ?? fallbackTime,
  });
  if (!eventKey || !cause || observedAt === null) return null;
  const prior = fieldMap(lease.pendingDemand);
  if (prior && (readMillis(prior.observedAt) ?? -1) > observedAt) return prior;
  return {
    eventKey, cause, observedAt,
    ...(extras.sourceGatewayId !== undefined ? { sourceGatewayId: extras.sourceGatewayId } : {}),
    ...(extras.sourceAssignmentEpoch !== undefined ? { sourceAssignmentEpoch: extras.sourceAssignmentEpoch } : {}),
  };
}

export function nextCompletedActivationLease(input: {
  lease: UserActivationLease;
  user: PlatformUserRecord;
  sizingKey: string | null;
  sizingProfile: GatewaySizingProfile | null;
  sourceGatewayId: string;
  sourceAssignmentEpoch: number;
  nextLeaseId: string;
  now: number;
}): UserActivationLease | null {
  if (!returningLeaseCanComplete(input.lease)) return null;
  const pending = fieldMap(input.lease.pendingDemand);
  if (!pending) {
    return parkedActivationLease(input.lease, input.now);
  }
  const { eventKey, cause, observedAt } = pendingDemandIdentity(pending);
  const slug = input.user.slug;
  const sizingKey = input.sizingKey;
  const sizingTier = isolatedSizingTier(input.sizingProfile);
  if (!eventKey || !cause || observedAt === null || !slug) {
    return parkedActivationLease(input.lease, input.now, {
      code: "pending-demand-invalid",
      message: "pending return demand was malformed",
    });
  }
  if (!userAllowsInteractiveAccess(input.user)) {
    return parkedActivationLease(input.lease, input.now, {
      code: "pending-demand-not-authorized",
      message: "pending demand was parked because interactive access ended",
    });
  }
  if (!sizingKey) {
    return parkedActivationLease(input.lease, input.now, {
      code: "pending-demand-not-entitled",
      message: "pending demand was parked because user entitlement ended",
    });
  }
  if (!sizingTier) {
    return parkedActivationLease(input.lease, input.now, {
      code: "pending-demand-manual-size-required",
      message: "pending demand requires an operator-selected instance size",
    });
  }
  return {
    leaseId: input.nextLeaseId,
    generation: input.lease.generation + 1,
    status: "requested",
    cause,
    eventKey,
    requestedAt: input.now,
    lastActiveAt: observedAt,
    requestedBy: "pending-return-demand",
    builderSlug: slug,
    sourceGatewayId: input.sourceGatewayId,
    sourceAssignmentEpoch: input.sourceAssignmentEpoch,
    entitlementTier: sizingKey,
    sizingTier,
  };
}

export function nextFailedActivationLease(
  lease: UserActivationLease,
  request: FailActivationLeaseInput,
  now: number,
): UserActivationLease | null {
  if (
    lease.leaseId !== request.leaseId ||
    lease.generation !== request.generation ||
    lease.targetGatewayId !== request.targetGatewayId ||
    (lease.status !== "provisioning" && lease.status !== "activating")
  ) {
    return null;
  }
  return {
    ...lease,
    status: "failed",
    failedAt: now,
    lastError: {
      at: now,
      code: "activation-migration-failed",
      message: request.message,
      operationId: request.operationId,
    },
  };
}

function leaseString(lease: UserActivationLease, key: string): string | null {
  const value = lease[key];
  return typeof value === "string" && value.length > 0 ? value : null;
}

function buildPlacementReceipt(input: {
  kind: PlacementReceiptKind;
  uid: string;
  lease: UserActivationLease;
  leaseId: string;
  generation: number;
  now: number;
  overrides: Partial<PlacementReceipt>;
}): PlacementReceipt {
  const gatewayId = leaseString(input.lease, "targetGatewayId");
  if (!gatewayId) {
    throw new IsolatedGatewayFenceError(
      `activation lease for ${input.uid} has no runtime gateway for its placement receipt`,
    );
  }
  return {
    schemaVersion: 1,
    kind: input.kind,
    at: input.now,
    builderSlug: leaseString(input.lease, "builderSlug"),
    leaseId: input.leaseId,
    generation: input.generation,
    cause: leaseString(input.lease, "cause"),
    sizingTier: leaseString(input.lease, "sizingTier"),
    entitlementTier: leaseString(input.lease, "entitlementTier"),
    gatewayId,
    sharedGatewayId: leaseString(input.lease, "sourceGatewayId"),
    requestedAt: readMillis(input.lease.requestedAt),
    wakeDurationMs: null,
    activeDurationMs: null,
    operationId: null,
    retirementOperationId: null,
    operatorTerminated: false,
    error: null,
    ...input.overrides,
  };
}

function durationSince(startedAt: number | null, now: number): number | null {
  return startedAt === null ? null : Math.max(0, now - startedAt);
}

function returningActivationLeaseMatches(
  lease: UserActivationLease | null,
  request: { leaseId: string; generation: number; targetGatewayId: string },
): lease is UserActivationLease {
  return [
    lease !== null,
    lease?.leaseId === request.leaseId,
    lease?.generation === request.generation,
    lease?.status === "returning",
    lease?.targetGatewayId === request.targetGatewayId,
  ].every(Boolean);
}

function servingAssignmentEpoch(assignment: GatewayAssignment | null, uid: string, gatewayId: string): number | null {
  return assignment !== null && assignment.uid === uid && assignment.gatewayId === gatewayId &&
    assignment.state === "serving" && Number.isSafeInteger(assignment.epoch)
    ? assignment.epoch
    : null;
}

function newHomeAdmitted(user: PlatformUserRecord, lease: UserActivationLease): boolean {
  const home = fieldMap(user.home.homeStorage);
  const migration = fieldMap(user.home.homeMigration);
  return Boolean(home && home.admittedAt === undefined && migration?.phase === "complete" &&
      fieldMap(migration.proof)?.status === "ready" && fieldMap(migration.target)?.id === fieldMap(home.disk)?.id &&
      user.gateway?.gatewayId === lease.targetGatewayId);
}

async function assertPreparedDestinationDoesNotBlockReturn(transaction: PlatformStateTransaction,
  lease: UserActivationLease, request: AdvanceActivationLeaseInput, now: number): Promise<void> {
  if (request.toStatus !== "returning" || typeof lease.targetGatewayId !== "string" || lease.returnRequestedAt != null) return;
  if (!await builderHasPreparedRebuildDestination(transaction, request.uid, lease.targetGatewayId, now)) return;
  const operation = request.operationId ? await transaction.journal.operations.get(request.operationId) : null;
  if (operation?.input.durableRecovery !== true) {
    throw new IsolatedGatewayFenceError("Builder return is held while a durable rebuild destination is prepared");
  }
}

export async function advanceActivationLease(
  input: Pick<IsolatedLifecycleDeps, "store" | "now" | "requireOwner">,
  given: AdvanceActivationLeaseInput,
  mode: LifecycleMode = "apply",
): Promise<void> {
  await input.store.transaction({ label: "disposable-gateway.advance-lease", readOnly: mode === "plan" }, async (transaction) => {
    await input.requireOwner(transaction);
    const user = await transaction.users.records.get(given.uid);
    const lease = user?.activationLease ?? null;
    if (!user || !lease) {
      throw new IsolatedGatewayFenceError(`activation lease for ${given.uid} is missing`);
    }
    const request = withCanonicalOperationId(lease, given);
    const now = input.now();
    const snapshot = withActivationRequestSnapshot(lease, user.slug);
    const next = nextActivationLease(snapshot, request, now);
    if (!next) {
      if (activationLeaseAdvanceAlreadyApplied(lease, request)) {
        return;
      }
      throw new IsolatedGatewayFenceError(`activation lease for ${request.uid} changed`);
    }
    await assertPreparedDestinationDoesNotBlockReturn(transaction, lease, request, now);
    if (mode === "plan") return;
    const admitHome = request.toStatus === "active" && newHomeAdmitted(user, lease);
    const backupRelease = request.toStatus === "active" ? await planRestoredHomeBackupRelease(transaction, user, lease, now) : null;
    if (request.toStatus === "active") {
      await transaction.users.placementReceipts.create(request.uid, buildPlacementReceipt({
        kind: "activated",
        uid: request.uid,
        lease: snapshot,
        leaseId: request.leaseId,
        generation: request.generation,
        now,
        overrides: {
          wakeDurationMs: durationSince(readMillis(snapshot.requestedAt), now),
          operationId: leaseString(snapshot, "activationOperationId"),
        },
      }));
    }
    await transaction.users.records.setActivationLease(request.uid, next, exactLeaseFence(lease, [request.fromStatus]));
    if (backupRelease) await transaction.journal.operations.create(backupRelease);
    if (admitHome) {
      await transaction.users.records.patch(request.uid, { home: { homeStorage: { ...user.home.homeStorage, admittedAt: now } } });
    }
  });
}

async function completeReturningLeaseState(
  readAssignment: () => Promise<GatewayAssignment | null>,
  identity: { userUid: string; sourceGatewayId: string }, lease: UserActivationLease, now: () => number,
  completed: (sourceAssignmentEpoch: number) => UserActivationLease | null,
): Promise<UserActivationLease> {
  let next = completed(0);
  if (next?.status === "requested") {
    const epoch = servingAssignmentEpoch(await readAssignment(), identity.userUid, identity.sourceGatewayId);
    next = epoch === null ? parkedActivationLease(lease, now(), {
      code: "pending-demand-assignment-unavailable",
      message: "pending demand was parked because the shared assignment fence was unavailable",
    }) : completed(epoch);
  }
  if (!next) throw new IsolatedGatewayFenceError(`returning activation lease for ${identity.userUid} is invalid`);
  return next;
}

export async function completeActivationLease(
  input: Pick<IsolatedLifecycleDeps, "store" | "readSizingKey" | "now" | "requireOwner"> & { leaseIdFactory?: () => string; archiveGrant?: ParkedHomeArchiveGrant },
  request: CompleteActivationLeaseInput,
  mode: LifecycleMode = "apply",
): Promise<void> {
  const nextLeaseId = (input.leaseIdFactory ?? randomUUID)();
  await checkPlacementOwner(input);
  const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now: input.now() };
  await withCurrentSizingKey(sizingKeyRead, ({ sizingKey, profile: sizingProfile, assertCurrent }) => input.store.transaction({ label: "disposable-gateway.complete-lease", readOnly: mode === "plan" }, async (transaction) => {
    await input.requireOwner(transaction);
    const user = await transaction.users.records.get(request.uid);
    assertCurrent(user);
    const lease = user?.activationLease ?? null;
    if (!user || !returningActivationLeaseMatches(lease, request)) {
      throw new IsolatedGatewayFenceError(`returning activation lease for ${request.uid} changed`);
    }
    const sourceGatewayId = user.gateway?.gatewayId ?? null;
    if (!sourceGatewayId || sourceGatewayId === request.targetGatewayId) {
      throw new IsolatedGatewayFenceError(`User ${request.uid} has not returned from ${request.targetGatewayId}`);
    }
    const snapshot = withActivationRequestSnapshot(lease, user.slug);
    const completed = (sourceAssignmentEpoch: number) => nextCompletedActivationLease({
      lease: snapshot,
      user,
      sizingKey,
      sizingProfile,
      sourceGatewayId,
      sourceAssignmentEpoch,
      nextLeaseId,
      now: input.now(),
    });
    const next = await completeReturningLeaseState(
      () => transaction.gateways.assignments.get(sourceGatewayId, request.uid),
      { userUid: request.uid, sourceGatewayId }, lease, input.now, completed,
    );
    if (mode === "plan") return;
    const now = input.now();
    const archive = request.parked ? await planReturnedHomeArchive(transaction, user, next, input.archiveGrant, now) : undefined;
    await archive?.();
    await transaction.users.placementReceipts.create(request.uid, buildPlacementReceipt({
      kind: "returned",
      uid: request.uid,
      lease: snapshot,
      leaseId: request.leaseId,
      generation: request.generation,
      now,
      overrides: {
        sharedGatewayId: sourceGatewayId,
        activeDurationMs: durationSince(readMillis(lease.activeAt), now),
        operationId: leaseString(lease, "returnOperationId"),
        retirementOperationId: request.parked
          ? null
          : placementRetireOperationId(request.uid, request.targetGatewayId, request.generation),
        operatorTerminated: readMillis(lease.operatorTerminateRequestedAt) !== null,
      },
    }));
    await transaction.users.records.setActivationLease(request.uid, next, exactLeaseFence(lease, ["returning"]));
  }));
}

export async function failActivationLease(
  input: Pick<IsolatedLifecycleDeps, "store" | "now" | "requireOwner" | "sourceRecoveryPending">,
  request: FailActivationLeaseInput,
  mode: LifecycleMode = "apply",
): Promise<void> {
  await input.store.transaction({ label: "disposable-gateway.fail-lease", readOnly: mode === "plan" }, async (transaction) => {
    await input.requireOwner(transaction);
    const user = await transaction.users.records.get(request.uid);
    const lease = user?.activationLease ?? null;
    if (!user || !lease) {
      throw new IsolatedGatewayFenceError(`activation lease for ${request.uid} is missing`);
    }
    const now = input.now();
    const next = nextFailedActivationLease(lease, request, now);
    if (!next) {
      if (
        lease.leaseId === request.leaseId &&
        lease.generation === request.generation &&
        lease.status === "failed"
      ) {
        return;
      }
      throw new IsolatedGatewayFenceError(`activation lease for ${request.uid} changed before failure cleanup`);
    }
    await assertActivationSourceRecoveryReleased(input, transaction, {
      targetGatewayId: request.targetGatewayId,
      generation: request.generation,
      failedActivationCleanup: request.operationId === builderActivateOperationId(request.targetGatewayId, request.generation),
    });
    if (mode === "plan") return;
    await recordActivationFailure(transaction, lease, request, now);
    await transaction.users.records.setActivationLease(request.uid, next, exactLeaseFence(lease, ["provisioning", "activating"]));
  });
}

export async function recordActivationFailure(
  transaction: PlatformStateTransaction,
  lease: UserActivationLease,
  request: FailActivationLeaseInput,
  now: number,
  parked = false,
): Promise<void> {
  await transaction.users.placementReceipts.create(request.uid, buildPlacementReceipt({
    kind: "activation-failed",
    uid: request.uid,
    lease,
    leaseId: request.leaseId,
    generation: request.generation,
    now,
    overrides: {
      wakeDurationMs: durationSince(readMillis(lease.requestedAt), now),
      operationId: request.operationId,
      retirementOperationId: parked ? null : placementRetireOperationId(
        request.uid,
        request.targetGatewayId,
        request.generation,
      ),
      error: request.message,
    },
  }));
}

export function nextSizingKeyTransitionLease(
  user: PlatformUserRecord,
  sizingKey: string | null,
  request: SizingKeyTransitionInput,
  now: number,
): UserActivationLease {
  const lease = user.activationLease;
  if (!lease || lease.status !== "active" || lease.leaseId !== request.leaseId || lease.generation !== request.generation ||
      lease.targetGatewayId !== request.targetGatewayId || user.gateway?.gatewayId !== request.targetGatewayId ||
      !userAllowsInteractiveAccess(user) || sizingKey !== request.sizingKey) {
    throw new IsolatedGatewayFenceError("User tier transition authority changed");
  }
  return { ...lease, returnRequestedAt: now, returnReason: "tier-change", pendingDemand: {
    cause: "manual", eventKey: `tier:${request.leaseId}:${request.generation}:${request.sizingKey}`, observedAt: now,
  } };
}

export async function requestSizingKeyTransition(
  input: Pick<IsolatedLifecycleDeps, "store" | "readSizingKey" | "now" | "requireOwner" | "mutations">,
  request: SizingKeyTransitionInput,
  mode: LifecycleMode = "apply",
): Promise<void> {
  await checkPlacementOwner(input);
  const sizingProfile = await input.store.config.orchestrator.getSizingProfile(request.sizingKey);
  if (sizingProfile.isolation !== "isolated") throw new IsolatedGatewayFenceError("User tier requires an operator-selected VM policy");
  const vmProfile = sizingProfile.computer;
  const transition = async () => {
    const now = input.now();
    const sizingKeyRead = { store: input.store, readSizingKey: input.readSizingKey, uid: request.uid, now };
    await withCurrentSizingKey(sizingKeyRead, ({ sizingKey, assertCurrent }) => input.store.transaction({ label: "disposable-gateway.tier-transition", readOnly: mode === "plan" }, async (transaction) => {
      await input.requireOwner(transaction);
      const user = await transaction.users.records.get(request.uid);
      assertCurrent(user);
      if (!user) throw new IsolatedGatewayFenceError("User owner disappeared");
      const lease = nextSizingKeyTransitionLease(user, sizingKey, request, now);
      if (mode === "plan") return;
      await transaction.users.records.setActivationLease(request.uid, lease, exactLeaseFence(lease, ["active"]));
    }));
  };
  if (mode === "plan") {
    await transition();
    return;
  }
  await input.mutations({
    actor: ISOLATED_GATEWAY_LIFECYCLE_ACTOR, forced: false, what: "change-builder-tier", why: "Apply the current sizing profile while preserving home data",
    target: { uid: request.uid, gatewayId: request.targetGatewayId }, preActionStatus: { leaseId: request.leaseId, generation: request.generation },
    mutation: { tier: request.sizingKey, desiredHomeGiB: vmProfile.homeSizeGiB },
    action: transition,
  });
}

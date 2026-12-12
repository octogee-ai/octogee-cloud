import { randomUUID } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import type { Request, Response, Router } from "express";
import { isReleasePayload, releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { gatewayHeartbeatMatchesImageTag, isGatewayImageTag } from "@octogee/shared/types/image-tag";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import type { GatewayDesiredStatus, OperationStatus } from "@octogee/shared/types/glm";
import {
  SHARED_POOL_SCALER_CREATOR,
  isSharedPoolMemberRoot,
  isSharedPoolSlotId,
  parseSharedPoolReplacements,
  type SharedPoolReplacement,
} from "@octogee/shared/types/shared-gateway-pool";
import { effectiveAgentStoreShardId, isValidAgentStoreShardId } from "@octogee/shared/types/agent-store-cells";
import type { AdminFleetMutationRunner } from "./admin-fleet-router.js";
import { resolveImmutableGatewayRelease, type CentralReleaseAuthority } from "./artifact-registry.js";
import {
  GATEWAY_CONFIG_SCHEMA_VERSION,
  InitialGatewayReleaseConflictError,
  writeInitialGatewayReleaseInTransaction,
  type GatewayArtifact,
  type GatewayMutableConfig,
} from "./gateway-live-release.js";
import { claimGatewayRetirementInStore, GatewayRetirementConflictError } from "./gateway-retirement-claim.js";
import {
  FLEET_STATE_SECTIONS_ERROR,
  readGatewayReleaseRows,
  selectSharedReleases,
  type InstalledSharedReleaseReader,
  parseFleetStateSections,
  readFleetStateSections,
  readSharedGatewayAutoscalingOrNull,
  type GatewayKubernetesReader,
  type SourceRecoveryPendingReader,
} from "./fleet-state-sections.js";
import { fleetOperationLockResources } from "./fleet-operation-lock.js";
import { FleetMutationRefusedError } from "./normal-fleet-mutation.js";
import { isNativeReturnDrainPairProtected, readNativeReturnSharedDrains } from "./held-native-return-repair.js";
import { parkedHomeUnderSnapshotCustody } from "./parked-home-archive.js";
import { timestampMillis } from "./timestamps.js";
import type { ProvisioningReadiness } from "./provisioning-sync.js";
import { FenceMismatchError } from "./platform-state/errors.js";
import type { FleetRegistryRecord } from "./platform-state/fleet-registry.js";
import type { GatewayRoot } from "./platform-state/gateways.js";
import type { OperationRecord } from "./platform-state/operations.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "./platform-state/store.js";

export const SHARED_POOL_AUTOMATION_SOURCE = "shared-pool-scaler";

const OPERATION_STATUSES = ["pending", "running", "succeeded", "failed", "rolled-back"] as const satisfies readonly OperationStatus[];

type SharedDrainPair = Pick<SharedPoolReplacement, "sourceGatewayId" | "targetGatewayId">;
type RepointableSharedDrain = SharedDrainPair & { sourceOpenClawSha: string };
type SharedDrainMoveProof = (transaction: PlatformStateTransaction, operation: Stored<OperationRecord>) => Promise<boolean>;

export interface AdminSharedPoolRouterDeps {
  store: PlatformStateStore;
  observeNativeReturnSharedDrains?: boolean;
  readInstalledSharedRelease?: InstalledSharedReleaseReader | undefined;
  releaseEnvironment?: "test" | "prod" | null;
  releaseAuthority?: CentralReleaseAuthority;
  platformArtifact?: GatewayArtifact;
  controllerStartedAt?: number | undefined;
  journal: AdminFleetMutationRunner;
  now?: () => number;
  provisioningReadiness?: ((uid: string) => ProvisioningReadiness | null) | undefined;
  readGatewayKubernetes?: GatewayKubernetesReader | undefined;
  sourceRecoveryPending?: SourceRecoveryPendingReader | undefined;
  proveSharedDrainMove?: SharedDrainMoveProof | undefined;
}

class PreconditionFailed extends Error {}

type Outcome<T> = { ok: true; value: T } | { ok: false; status: number; body: Record<string, unknown> };

const STATUS_TRANSITIONS = {
  "begin-drain": { from: ["running"], to: "draining" },
  "resume-member": { from: ["draining"], to: "running" },
  "supersede-replacement": { from: ["running", "draining"], to: "running" },
} as const satisfies Record<string, { from: readonly GatewayDesiredStatus[]; to: GatewayDesiredStatus }>;

type StatusDecision = keyof typeof STATUS_TRANSITIONS;

function isStatusDecision(value: unknown): value is StatusDecision {
  return typeof value === "string" && Object.hasOwn(STATUS_TRANSITIONS, value);
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

function isNonNegativeInteger(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

export function sharedSlotMutableConfig(agentStoreShardId?: string | null): GatewayMutableConfig {
  return {
    configSchemaVersion: GATEWAY_CONFIG_SCHEMA_VERSION,
    profile: null,
    gatewayClass: "shared",
    imageProfile: "standard",
    sizingTier: null,
    gcpProject: null,
    gatewayContainerSecurityContext: null,
    serviceAccountName: null,
    serviceAccount: null,
    builderAccess: null,
    ownerUid: null,
    builderSlug: null,
    modelBrokerLimits: null,
    ...(agentStoreShardId != null ? { agentStoreShardId } : {}),
  };
}

interface AutomationStateWrite {
  expectedSequence: number | null;
  replacements: SharedPoolReplacement[];
}

function parseAutomationState(value: unknown): AutomationStateWrite | string {
  if (!isRecord(value)) return "automationState is required";
  const { expectedSequence, replacements } = value;
  if (expectedSequence !== null && !isNonNegativeInteger(expectedSequence)) {
    return "automationState.expectedSequence must be null or a non-negative integer";
  }
  try {
    return { expectedSequence, replacements: parseSharedPoolReplacements(replacements) };
  } catch (error) {
    return `automationState.replacements is invalid: ${error instanceof Error ? error.message : String(error)}`;
  }
}

async function assertAutomationSequence(transaction: PlatformStateTransaction, expected: number | null) {
  const state = await transaction.controllerState.sharedPoolScaler.get();
  const actual = state?.actionSequence ?? null;
  if (actual !== expected) {
    throw new PreconditionFailed(`shared gateway automation sequence is ${actual ?? "absent"}, expected ${expected ?? "absent"}`);
  }
  return state;
}

async function writeAutomationState(
  transaction: PlatformStateTransaction,
  write: AutomationStateWrite,
  now: number,
  lastAction: Record<string, unknown> | null,
): Promise<void> {
  const sequence = nextAutomationSequence(write);
  if (lastAction === null && write.expectedSequence !== null) {
    await transaction.controllerState.sharedPoolScaler.patch({
      actionSequence: sequence,
      lastActionAt: now,
      replacements: write.replacements,
    }, { actionSequence: write.expectedSequence });
    return;
  }
  await transaction.controllerState.sharedPoolScaler.put({
    schemaVersion: 1,
    actionSequence: sequence,
    lastActionAt: now,
    replacements: write.replacements,
    ...(lastAction ? { lastAction } : {}),
    updatedAt: now,
  }, write.expectedSequence === null ? "absent" : { actionSequence: write.expectedSequence });
}

function nextAutomationSequence(write: AutomationStateWrite): number {
  return (write.expectedSequence ?? 0) + 1;
}

function sharedPoolMember(root: Stored<GatewayRoot> | null, gatewayId: string): Stored<GatewayRoot> {
  if (root === null) throw new PreconditionFailed(`gateway ${gatewayId} does not exist`);
  if (!isSharedPoolMemberRoot(root) || root.ownerUid !== null || root.builderSlug !== null || root.allocation != null) {
    throw new PreconditionFailed(`gateway ${gatewayId} is not a shared pool member`);
  }
  return root;
}

function matchesPair(pair: SharedDrainPair, expected: SharedDrainPair): boolean {
  return pair.sourceGatewayId === expected.sourceGatewayId && pair.targetGatewayId === expected.targetGatewayId;
}

function parseOldPair(value: unknown, source: unknown, target: string): SharedDrainPair | null {
  if (!isRecord(value) || Object.keys(value).length !== 2 || !isSharedPoolSlotId(value.sourceGatewayId) ||
      !isSharedPoolSlotId(value.targetGatewayId) || value.sourceGatewayId !== source ||
      value.targetGatewayId === target || value.sourceGatewayId === value.targetGatewayId || source === target) return null;
  return { sourceGatewayId: value.sourceGatewayId, targetGatewayId: value.targetGatewayId };
}

function idleSharedRoot(root: Stored<GatewayRoot> | null, status: GatewayDesiredStatus): root is Stored<GatewayRoot> {
  return root !== null && isSharedPoolMemberRoot(root) && root.desiredStatus === status &&
    root.ownerUid === null && root.builderSlug === null && root.allocation == null &&
    root.runtimeRestartFence === undefined && root.retirementClaim == null;
}

function liveSharedRuntimeMatches(runtime: FleetRegistryRecord | null, root: GatewayRoot, now: number): runtime is FleetRegistryRecord {
  if (!runtime || runtime.lifecycle !== "serving" || runtime.release !== root.liveRelease) return false;
  const { heartbeat } = runtime;
  const at = timestampMillis(heartbeat.lastHeartbeatAt);
  return heartbeat.status === "ready" && at != null && at > 0 && at <= now && now - at <= GATEWAY_UNREACHABLE_AFTER_MS;
}

async function verifiedLiveSharedRelease(
  transaction: PlatformStateTransaction, root: GatewayRoot, runtime: FleetRegistryRecord | null, now: number,
) {
  if (root.liveRelease === null || root.liveRelease !== root.desiredRelease || root.liveRelease !== root.latestRelease ||
      !liveSharedRuntimeMatches(runtime, root, now)) return null;
  const live = await transaction.gateways.releases.get(root.gatewayId, root.liveRelease);
  if (!live || live.gatewayId !== root.gatewayId || live.release !== root.liveRelease || !isReleasePayload(live.payload) ||
      live.payloadHash !== releasePayloadHash(live.payload) || runtime.helm.imageRepository !== live.payload.imageRepository ||
      runtime.helm.imageTag !== live.payload.imageTag || !gatewayHeartbeatMatchesImageTag(runtime.heartbeat.version, live.payload.imageTag)) return null;
  return { payload: live.payload, payloadHash: live.payloadHash };
}

function touchesGateway(operation: Stored<OperationRecord>, gatewayId: string): boolean {
  return operation.gatewayId === gatewayId || operation.input.gatewayId === gatewayId ||
    fleetOperationLockResources({ id: operation.id, kind: operation.kind, input: operation.input,
      userMigrationV2: operation.userMigrationV2 }).has(gatewayId);
}

function runtimeHasNoMountedOwners(runtime: FleetRegistryRecord | null): boolean {
  const heartbeat = runtime?.heartbeat;
  return Array.isArray(heartbeat?.mountedCustomers) && heartbeat.mountedCustomers.length === 0 &&
    (heartbeat.migratingIn === undefined || (Array.isArray(heartbeat.migratingIn) && heartbeat.migratingIn.length === 0));
}

async function proveOldTargetWork(
  transaction: PlatformStateTransaction, pair: SharedDrainPair, active: readonly Stored<OperationRecord>[],
  now: number, proveMove: SharedDrainMoveProof,
): Promise<boolean> {
  const { sourceGatewayId, targetGatewayId } = pair;
  if (active.some(operation => operation.status === "running" && touchesGateway(operation, sourceGatewayId))) return false;
  for (const operation of active.filter(operation => touchesGateway(operation, targetGatewayId))) {
    if (operation.input.fromGatewayId !== sourceGatewayId || operation.input.toGatewayId !== targetGatewayId ||
        operation.createdAt >= now || !(await proveMove(transaction, operation))) return false;
  }
  return true;
}

async function hasServingRosterForReplacement(transaction: PlatformStateTransaction, gatewayId: string): Promise<boolean> {
  const [assignments, config] = await Promise.all([
    transaction.gateways.assignments.list(gatewayId), readSharedGatewayAutoscalingOrNull(transaction),
  ]);
  return config?.enabled === true && assignments.length > 0 && assignments.length <= config.buildersPerGateway &&
    assignments.every(assignment => assignment.state === "serving");
}

async function proveOldSharedDrain(
  transaction: PlatformStateTransaction, pair: SharedPoolReplacement, active: readonly Stored<OperationRecord>[],
  now: number, proveMove: SharedDrainMoveProof,
) {
  if (pair.updatedAt >= now) return null;
  const { sourceGatewayId, targetGatewayId } = pair;
  const [source, target, assignments, sourceRuntime, targetRuntime] = await Promise.all([
    transaction.gateways.roots.get(sourceGatewayId), transaction.gateways.roots.get(targetGatewayId),
    transaction.gateways.assignments.list(targetGatewayId), transaction.fleetRegistry.get(sourceGatewayId),
    transaction.fleetRegistry.get(targetGatewayId),
  ]);
  if (!idleSharedRoot(source, "draining") || !idleSharedRoot(target, "running") ||
      assignments.length !== 0 || !runtimeHasNoMountedOwners(targetRuntime)) return null;
  const [sourceRelease, targetRelease, protectedReturn, transferTasks] = await Promise.all([
    verifiedLiveSharedRelease(transaction, source, sourceRuntime, now), verifiedLiveSharedRelease(transaction, target, targetRuntime, now),
    isNativeReturnDrainPairProtected(transaction, sourceGatewayId, "source"), transaction.migrationTasks.listByStatus(["running"]),
  ]);
  const sourceOpenClawSha = sourceRelease?.payload.openclawSourceSha;
  if (!sourceOpenClawSha || !targetRelease || protectedReturn ||
      transferTasks.some(task => [task.sourceGatewayId, task.targetGatewayId].some(id => id === sourceGatewayId || id === targetGatewayId))) return null;
  if (!(await hasServingRosterForReplacement(transaction, sourceGatewayId)) ||
      !(await proveOldTargetWork(transaction, pair, active, now, proveMove))) return null;
  return { sourceOpenClawSha, oldTargetPayloadHash: targetRelease.payloadHash };
}

async function authorizePairReplacement(
  transaction: PlatformStateTransaction, previous: readonly SharedPoolReplacement[], write: AutomationStateWrite,
  request: { pair: SharedDrainPair; gatewayId: string; at: number; artifact: GatewayArtifact }, proveMove: SharedDrainMoveProof | undefined,
): Promise<AutomationStateWrite> {
  const { pair, gatewayId, at, artifact } = request;
  const old = previous.find(item => matchesPair(item, pair));
  const next = write.replacements.find(item => matchesPair(item, { sourceGatewayId: pair.sourceGatewayId, targetGatewayId: gatewayId }));
  const unrelated = write.replacements.filter(item => item !== next);
  if (!old || !next || !proveMove || !isDeepStrictEqual(unrelated, previous.filter(item => item !== old))) {
    throw new PreconditionFailed("old Shared drain pair is no longer eligible for replacement");
  }
  const proof = await proveOldSharedDrain(transaction, old, await transaction.journal.operations.listByStatus(["pending", "running"]), at, proveMove);
  if (!proof || proof.sourceOpenClawSha !== artifact.openclawSourceSha || proof.oldTargetPayloadHash === releasePayloadHash(artifact)) {
    throw new PreconditionFailed("old Shared drain pair is no longer eligible for replacement");
  }
  return { ...write, replacements: write.replacements.map(item => item === next ? { ...next, updatedAt: at } : item) };
}

function ordinaryPairsMatchAdd(
  previous: readonly SharedPoolReplacement[], next: readonly SharedPoolReplacement[], gatewayId: string, replacesGatewayId: string | null,
): boolean {
  const expected = replacesGatewayId === null ? null : next.find(pair => matchesPair(pair, { sourceGatewayId: replacesGatewayId, targetGatewayId: gatewayId }));
  return (replacesGatewayId === null || expected != null) && isDeepStrictEqual(next.filter(pair => pair !== expected), previous);
}

async function automationStateForAdd(
  transaction: PlatformStateTransaction, write: AutomationStateWrite,
  request: { oldPair: SharedDrainPair | null; gatewayId: string; replacesGatewayId: string | null; at: number; artifact: GatewayArtifact },
  proveMove: SharedDrainMoveProof | undefined,
): Promise<AutomationStateWrite> {
  const state = await assertAutomationSequence(transaction, write.expectedSequence);
  const previous = state?.replacements ?? [];
  if (request.oldPair) {
    return authorizePairReplacement(transaction, previous, write, { ...request, pair: request.oldPair }, proveMove);
  }
  if (!ordinaryPairsMatchAdd(previous, write.replacements, request.gatewayId, request.replacesGatewayId)) {
    throw new PreconditionFailed("Shared member add does not have exact authority for its requested drain pairs");
  }
  return write;
}

function oldPairRequest(body: Record<string, unknown>, replacesGatewayId: unknown, gatewayId: string): SharedDrainPair | string | null {
  if (body.replaceOldPair === undefined) return null;
  return parseOldPair(body.replaceOldPair, replacesGatewayId, gatewayId) ??
    "replaceOldPair must name the exact source and old target of a platform replacement";
}

function sharedReplacementAddInput(replacesGatewayId: unknown, oldPair: SharedDrainPair | null) {
  if (oldPair) return { replacesGatewayId: oldPair.sourceGatewayId, replaceOldPair: oldPair };
  return typeof replacesGatewayId === "string" ? { replacesGatewayId } : {};
}

async function repointableSharedDrains(
  transaction: PlatformStateTransaction, pairs: readonly SharedPoolReplacement[], now: number, proveMove: SharedDrainMoveProof,
): Promise<RepointableSharedDrain[]> {
  if (!pairs.length) return [];
  const active = await transaction.journal.operations.listByStatus(["pending", "running"]);
  const eligible: RepointableSharedDrain[] = [];
  for (const pair of pairs) {
    const proof = await proveOldSharedDrain(transaction, pair, active, now, proveMove);
    if (proof) {
      eligible.push({ sourceGatewayId: pair.sourceGatewayId, targetGatewayId: pair.targetGatewayId, sourceOpenClawSha: proof.sourceOpenClawSha });
    }
  }
  return eligible;
}

async function assertAssignmentCount(transaction: PlatformStateTransaction, gatewayId: string, expected: unknown): Promise<void> {
  if (expected === undefined) return;
  if (!isNonNegativeInteger(expected)) throw new PreconditionFailed("expectedAssignmentCount must be a non-negative integer");
  const actual = (await transaction.gateways.assignments.list(gatewayId)).length;
  if (actual !== expected) {
    throw new PreconditionFailed(`gateway ${gatewayId} has ${actual} assignments, expected ${expected}`);
  }
}

function preconditionBody(error: unknown): Record<string, unknown> | null {
  if (error instanceof FleetMutationRefusedError) return preconditionBody(error.refusal);
  if (error instanceof PreconditionFailed || error instanceof FenceMismatchError || error instanceof InitialGatewayReleaseConflictError) {
    return { code: "precondition-failed", error: error.message };
  }
  if (error instanceof GatewayRetirementConflictError) return { code: "retirement-conflict", error: error.message };
  return null;
}

async function settle<T>(res: Response, run: () => Promise<T>, status: number): Promise<void> {
  try {
    res.status(status).json(await run());
  } catch (error) {
    const body = preconditionBody(error);
    if (body === null) throw error;
    res.status(409).json(body);
  }
}

function outcomeResult<T>(outcome: Outcome<T>) {
  return outcome.ok ? { outcome: "completed" as const } : { outcome: "failed" as const, error: String(outcome.body.error) };
}

function parseStatuses(raw: unknown): OperationStatus[] | null {
  if (raw === undefined) return ["pending", "running"];
  if (typeof raw !== "string") return null;
  const statuses = raw.split(",").map((status) => status.trim()).filter((status) => status !== "");
  return statuses.length > 0 && statuses.every((status) => (OPERATION_STATUSES as readonly string[]).includes(status))
    ? statuses as OperationStatus[]
    : null;
}

export interface FleetStateUser {
  readonly uid: string;
  readonly slug: string | null;
  readonly admitted: boolean;
  readonly agentStoreShardId?: string;
  readonly accountLifecycle: PlatformUserRecord["accountLifecycle"];
  readonly provisioning: { readonly status?: string };
  readonly gateway: { readonly gatewayId: string } | null;
  readonly openclaw: { readonly managedBy?: "cowboy" | "operator" };
  readonly fences: Pick<PlatformUserRecord["fences"], "restoreFence" | "sourceTransferFence">;
  readonly homeArchiveUnderSnapshotCustody?: true;
  readonly provisioningReady?: ProvisioningReadiness | null;
}

function fleetStateUser(
  user: PlatformUserRecord,
  provisioningReadiness: ((uid: string) => ProvisioningReadiness | null) | undefined,
): FleetStateUser {
  const { restoreFence, sourceTransferFence } = user.fences;
  return {
    uid: user.uid,
    slug: user.slug,
    admitted: user.admitted,
    ...(user.agentStoreShardId != null ? { agentStoreShardId: user.agentStoreShardId } : {}),
    ...(parkedHomeUnderSnapshotCustody(user) ? { homeArchiveUnderSnapshotCustody: true } : {}),
    accountLifecycle: user.accountLifecycle,
    provisioning: user.provisioning.status === undefined ? {} : { status: user.provisioning.status },
    gateway: user.gateway === null ? null : { gatewayId: user.gateway.gatewayId },
    openclaw: user.openclaw.managedBy === undefined ? {} : { managedBy: user.openclaw.managedBy },
    fences: {
      ...(restoreFence === undefined ? {} : { restoreFence }),
      ...(sourceTransferFence === undefined ? {} : { sourceTransferFence }),
    },
    ...(provisioningReadiness === undefined ? {} : { provisioningReady: provisioningReadiness(user.uid) }),
  };
}

export async function readFleetState(store: PlatformStateStore, input: {
  operationStatuses: readonly OperationStatus[];
  observeNativeReturnSharedDrains?: boolean;
  proveSharedDrainMove?: SharedDrainMoveProof | undefined;
  readInstalledSharedRelease?: InstalledSharedReleaseReader | undefined;
  platformArtifact?: GatewayArtifact | undefined;
  controllerStartedAt?: number | undefined;
  now: number;
  provisioningReadiness?: ((uid: string) => ProvisioningReadiness | null) | undefined;
}) {
  const { releaseRows, ...state } = await store.transaction({ label: "admin.fleet.state", readOnly: true }, async (transaction) => {
    const [config, automation, users, gateways, assignments, runtimes, operations, sharedGatewayAutoscaling] = await Promise.all([
      transaction.config.orchestrator.get(),
      transaction.controllerState.sharedPoolScaler.get(),
      transaction.users.records.listAll(),
      transaction.gateways.roots.list(),
      transaction.gateways.assignments.listAll(),
      transaction.fleetRegistry.list(),
      transaction.journal.operations.listByStatus(input.operationStatuses),
      readSharedGatewayAutoscalingOrNull(transaction),
    ]);
    return {
      generatedAt: input.now,
      fleetControllerStartedAt: input.controllerStartedAt ?? null,
      releaseRows: await readGatewayReleaseRows(transaction.gateways, gateways),
      config: {
        sharedGatewayAutoscaling,
        sizingProfiles: config?.sizingProfiles ?? {},
        disposableGatewayIdleMs: config?.disposableGatewayIdleMs ?? null,
      },
      sharedPoolAutomation: automation,
      ...(input.proveSharedDrainMove ? { repointableSharedDrains: await repointableSharedDrains(transaction, automation?.replacements ?? [], input.now, input.proveSharedDrainMove) } : {}),
      users: users.map((user) => fleetStateUser(user, input.provisioningReadiness)),
      gateways,
      assignments,
      runtimes,
      operations,
      ...(input.observeNativeReturnSharedDrains ? { heldNativeSharedDrains: await readNativeReturnSharedDrains(transaction, operations, input.now) } : {}),
    };
  });
  return { ...state, ...await selectSharedReleases(releaseRows, input.platformArtifact, input.readInstalledSharedRelease) };
}

type AutomationAddOperation = Stored<OperationRecord> & { gatewayId: string; input: Record<string, unknown> & { imageTag: string } };

function isAutomationAddOperation(value: Stored<OperationRecord> | null): value is AutomationAddOperation {
  if (value === null || !isRecord(value.input)) return false;
  return value.kind === "add-gateway" &&
    value.status === "running" &&
    value.createdBy === SHARED_POOL_SCALER_CREATOR &&
    isSharedPoolSlotId(value.gatewayId) &&
    value.input.gatewayId === value.gatewayId &&
    value.input.source === SHARED_POOL_AUTOMATION_SOURCE &&
    typeof value.input.imageTag === "string" &&
    isGatewayImageTag(value.input.imageTag);
}

async function slotServingBlocker(
  transaction: PlatformStateTransaction,
  gatewayId: string,
  addedImageTag: string,
): Promise<string | null> {
  const [root, runtime] = await Promise.all([
    transaction.gateways.roots.get(gatewayId),
    transaction.fleetRegistry.get(gatewayId),
  ]);
  if (root === null || root.desiredStatus !== "running" || root.liveRelease === null || root.liveRelease !== root.desiredRelease) {
    return "shared gateway is not running its desired release";
  }
  if (runtime === null || runtime.release !== root.liveRelease || runtime.lifecycle !== "serving") {
    return "shared gateway runtime is not serving its live release";
  }
  const [liveRelease, firstRelease] = await Promise.all([
    transaction.gateways.releases.get(gatewayId, root.liveRelease),
    transaction.gateways.releases.get(gatewayId, 1),
  ]);
  return runtimeReadyOnAddedImage(runtime, liveRelease?.payload, firstRelease?.payload, addedImageTag)
    ? null
    : "shared gateway runtime is not ready on the image it was added with";
}

function runtimeReadyOnAddedImage(
  runtime: FleetRegistryRecord,
  payload: unknown,
  firstPayload: unknown,
  addedImageTag: string,
): boolean {
  return isReleasePayload(payload) &&
    isReleasePayload(firstPayload) &&
    firstPayload.imageTag === addedImageTag &&
    runtime.helm.imageTag === payload.imageTag &&
    runtime.heartbeat.status === "ready" &&
    gatewayHeartbeatMatchesImageTag(runtime.heartbeat.version, payload.imageTag);
}

async function completeHealthyAdd(
  transaction: PlatformStateTransaction,
  input: { gatewayId: string; operationId: string; controllerStartedAt: number; now: number },
): Promise<Outcome<{ operationId: string; gatewayId: string }>> {
  const { gatewayId, operationId, now } = input;
  const refused = (error: string): Outcome<never> => ({ ok: false, status: 409, body: { code: "precondition-failed", error, operationId, gatewayId } });
  const operation = await transaction.journal.operations.get(operationId);
  if (!isAutomationAddOperation(operation) || operation.gatewayId !== gatewayId) {
    return refused("operation is not a running automation add of this shared gateway");
  }
  const claimedAt = timestampMillis(operation.startedAt);
  if (claimedAt == null || claimedAt >= input.controllerStartedAt) {
    return refused("operation was not claimed by a previous fleet controller");
  }
  const blocker = await slotServingBlocker(transaction, gatewayId, operation.input.imageTag);
  if (blocker !== null) return refused(blocker);
  await transaction.journal.operations.patch(operation.id, {
    status: "succeeded",
    completedAt: now,
    lastProgressAt: now,
    output: { ...(isRecord(operation.output) ? operation.output : {}), mintRecovery: "healthy-slot-runtime" },
    steps: operation.steps.map((step) => step.status === "running" ? { ...step, status: "done" as const, completedAt: now } : step),
  }, { status: ["running"], startedAt: operation.startedAt });
  return { ok: true, value: { operationId, gatewayId } };
}

async function finishReplacement(
  transaction: PlatformStateTransaction,
  input: { sourceGatewayId: string; departedGatewayId: string; expectedAutomationSequence: number; now: number },
): Promise<{ sourceGatewayId: string; automationSequence: number }> {
  const { sourceGatewayId, departedGatewayId, expectedAutomationSequence } = input;
  const state = await transaction.controllerState.sharedPoolScaler.get();
  if (state === null || state.actionSequence !== expectedAutomationSequence) {
    throw new PreconditionFailed(`shared gateway automation sequence is ${state?.actionSequence ?? "absent"}, expected ${expectedAutomationSequence}`);
  }
  const replacement = state.replacements.find((candidate) => candidate.sourceGatewayId === sourceGatewayId);
  if (!replacement || (replacement.sourceGatewayId !== departedGatewayId && replacement.targetGatewayId !== departedGatewayId)) {
    throw new PreconditionFailed(`no replacement of ${sourceGatewayId} involves ${departedGatewayId}`);
  }
  if ((await transaction.gateways.roots.get(departedGatewayId)) !== null) {
    throw new PreconditionFailed(`gateway ${departedGatewayId} still exists`);
  }
  await transaction.controllerState.sharedPoolScaler.patch({
    replacements: state.replacements.filter((candidate) => candidate.sourceGatewayId !== sourceGatewayId),
    actionSequence: expectedAutomationSequence + 1,
    lastActionAt: input.now,
  }, { actionSequence: expectedAutomationSequence });
  return { sourceGatewayId, automationSequence: expectedAutomationSequence + 1 };
}

function refusalsBelowError(journal: AdminFleetMutationRunner): AdminFleetMutationRunner {
  return (input) => journal({
    ...input,
    action: async (claim) => {
      try {
        return await input.action(claim);
      } catch (error) {
        if (error instanceof Error && preconditionBody(error) !== null) throw new FleetMutationRefusedError(error);
        throw error;
      }
    },
  });
}

function newSharedGatewayId(): string {
  return `shared-${randomUUID().replaceAll("-", "").slice(0, 12)}`;
}

function parseOptionalShardId(value: unknown): { ok: true; shardId: string | undefined } | { ok: false; error: string } {
  if (value === undefined) return { ok: true, shardId: undefined };
  return isValidAgentStoreShardId(value)
    ? { ok: true, shardId: value }
    : { ok: false, error: "agentStoreShardId must match agent_store_NN" };
}

async function resolveReplacementShardId(
  transaction: PlatformStateTransaction,
  replacementSource: string | null,
  requestedShardId: string | undefined,
): Promise<string | undefined> {
  if (replacementSource === null) return requestedShardId;
  const sourceRoot = sharedPoolMember(await transaction.gateways.roots.get(replacementSource), replacementSource);
  if (requestedShardId !== undefined && effectiveAgentStoreShardId(sourceRoot.agentStoreShardId) !== requestedShardId) {
    throw new PreconditionFailed(
      `replacement shared gateway cell ${requestedShardId} does not match source ${replacementSource} cell ${effectiveAgentStoreShardId(sourceRoot.agentStoreShardId)}`,
    );
  }
  return requestedShardId ?? sourceRoot.agentStoreShardId ?? undefined;
}

async function sharedReleaseForAdd(deps: AdminSharedPoolRouterDeps, sourceSha: unknown) {
  if (sourceSha === undefined) {
    if (deps.platformArtifact) return { artifact: deps.platformArtifact, releaseMeta: {} };
    return { error: { status: 501, body: { error: "this fleet controller has no platform gateway build configured" } } };
  }
  const resolved = await resolveImmutableGatewayRelease(deps, sourceSha);
  if ("error" in resolved) return resolved;
  const { artifact, manifestDigest } = resolved.ok;
  return { artifact, releaseMeta: { sourceSha: resolved.ok.sourceSha, manifestDigest } };
}

// eslint-disable-next-line max-lines-per-function -- one mount point for the shared gateway automation verbs
export function addAdminSharedPoolRoutes(router: Router, deps: AdminSharedPoolRouterDeps): void {
  const { store } = deps;
  const journal = refusalsBelowError(deps.journal);
  const now = deps.now ?? Date.now;

  router.get("/fleet/state", async (req, res, next) => {
    try {
      const operationStatuses = parseStatuses(req.query.operationStatus);
      if (operationStatuses === null) {
        res.status(400).json({ error: `operationStatus must be a comma-separated list of ${OPERATION_STATUSES.join(", ")}` });
        return;
      }
      const targetSha = req.query.targetSourceSha;
      if (req.query.sections !== undefined || targetSha !== undefined) {
        const sections = parseFleetStateSections(req.query.sections);
        if (sections === null) {
          res.status(400).json({ error: FLEET_STATE_SECTIONS_ERROR });
          return;
        }
        if (targetSha !== undefined && !sections.includes("releases")) {
          res.status(400).json({ error: "targetSourceSha requires the releases section" });
          return;
        }
        const target = targetSha === undefined ? undefined : await resolveImmutableGatewayRelease(deps, targetSha);
        if (target && "error" in target) {
          res.status(target.error.status).json(target.error.body);
          return;
        }
        if (target) res.set("Cache-Control", "no-store");
        res.json(await readFleetStateSections(store, {
          sections,
          target: target?.ok,
          operationStatuses,
          platformArtifact: deps.platformArtifact,
          readInstalledSharedRelease: deps.readInstalledSharedRelease,
          controllerStartedAt: deps.controllerStartedAt,
          now: now(),
          projectUser: (user) => fleetStateUser(user, deps.provisioningReadiness),
          readGatewayKubernetes: deps.readGatewayKubernetes,
          sourceRecoveryPending: deps.sourceRecoveryPending,
        }));
        return;
      }
      res.json(await readFleetState(store, {
        operationStatuses,
        observeNativeReturnSharedDrains: deps.observeNativeReturnSharedDrains,
        proveSharedDrainMove: deps.proveSharedDrainMove,
        platformArtifact: deps.platformArtifact,
        readInstalledSharedRelease: deps.readInstalledSharedRelease,
        controllerStartedAt: deps.controllerStartedAt,
        now: now(),
        provisioningReadiness: deps.provisioningReadiness,
      }));
    } catch (error) {
      next(error);
    }
  });

  router.post("/shared-gateways", async (req: Request, res: Response, next) => {
    try {
      const body = (req.body ?? {}) as Record<string, unknown>;
      const automationState = parseAutomationState(body.automationState);
      if (typeof automationState === "string") {
        res.status(400).json({ error: automationState });
        return;
      }
      const { reason, replacesGatewayId } = body;
      if (reason !== "minimum-replicas" && reason !== "scale-out" && reason !== "platform-replacement") {
        res.status(400).json({ error: "reason must be minimum-replicas, scale-out or platform-replacement" });
        return;
      }
      if ((reason === "platform-replacement") !== (typeof replacesGatewayId === "string" && replacesGatewayId !== "")) {
        res.status(400).json({ error: "replacesGatewayId is required for, and only for, a platform replacement" });
        return;
      }
      const gatewayId = body.gatewayId === undefined ? newSharedGatewayId() : body.gatewayId;
      if (typeof gatewayId !== "string" || !/^shared-[a-f0-9]{12}$/.test(gatewayId)) {
        res.status(400).json({ error: "gatewayId must be shared- followed by 12 lowercase hex digits" });
        return;
      }
      const parsedShard = parseOptionalShardId(body.agentStoreShardId);
      if (!parsedShard.ok) {
        res.status(400).json({ error: parsedShard.error });
        return;
      }
      const requestedShardId = parsedShard.shardId;
      const oldPair = oldPairRequest(body, replacesGatewayId, gatewayId);
      if (typeof oldPair === "string") {
        res.status(400).json({ error: oldPair });
        return;
      }
      const release = await sharedReleaseForAdd(deps, body.sourceSha);
      if ("error" in release) {
        res.status(release.error.status).json(release.error.body);
        return;
      }
      const { artifact, releaseMeta } = release;
      const replacement = sharedReplacementAddInput(replacesGatewayId, oldPair);
      await settle(res, () => journal({
        req,
        what: "add shared gateway for automation",
        why: `shared gateway automation: ${reason}`,
        target: { gatewayId },
        preActionStatus: { exists: false, automationSequence: automationState.expectedSequence },
        mutation: { kind: "add-gateway", gatewayId, gatewayClass: "shared", addedBy: "automation", reason, ...(requestedShardId ? { agentStoreShardId: requestedShardId } : {}), ...replacement, ...releaseMeta, imageTag: artifact.imageTag },
        action: async () => store.transaction({ label: "admin.shared-pool.add" }, async (transaction) => {
          const at = now();
          const replacementSource = typeof replacesGatewayId === "string" ? replacesGatewayId : null;
          const shardId = await resolveReplacementShardId(transaction, replacementSource, requestedShardId);
          const automationWrite = await automationStateForAdd(transaction, automationState, {
            oldPair, gatewayId, replacesGatewayId: replacementSource, at, artifact,
          }, deps.proveSharedDrainMove);
          await writeInitialGatewayReleaseInTransaction(transaction, {
            gatewayId,
            createdBy: SHARED_POOL_SCALER_CREATOR,
            now: at,
            desiredStatus: "running",
            config: sharedSlotMutableConfig(shardId),
            artifact,
          });
          await writeAutomationState(transaction, automationWrite, at, null);
          const sequence = nextAutomationSequence(automationState);
          const operationId = await transaction.journal.operations.enqueue({
            kind: "add-gateway",
            status: "pending",
            origin: "automatic",
            createdBy: SHARED_POOL_SCALER_CREATOR,
            createdAt: at,
            startedAt: null,
            completedAt: null,
            gatewayId,
            input: {
              gatewayId,
              imageTag: artifact.imageTag,
              gatewayClass: "shared",
              source: SHARED_POOL_AUTOMATION_SOURCE,
              reason,
              ...replacement,
              ...releaseMeta,
            },
            steps: [],
          });
          return { gatewayId, operationId, automationSequence: sequence };
        }),
      }), 202);
    } catch (error) {
      next(error);
    }
  });

  router.post("/shared-gateways/:id/desired-status", async (req, res, next) => {
    try {
      const gatewayId = req.params.id as string;
      const body = (req.body ?? {}) as Record<string, unknown>;
      const automationState = parseAutomationState(body.automationState);
      if (typeof automationState === "string") {
        res.status(400).json({ error: automationState });
        return;
      }
      const { decision, expectedUpdatedAt } = body;
      if (!isStatusDecision(decision)) {
        res.status(400).json({ error: `decision must be one of ${Object.keys(STATUS_TRANSITIONS).join(", ")}` });
        return;
      }
      if (!isNonNegativeInteger(expectedUpdatedAt)) {
        res.status(400).json({ error: "expectedUpdatedAt is required" });
        return;
      }
      const transition = STATUS_TRANSITIONS[decision];
      await settle(res, () => journal({
        req,
        what: "change shared gateway desired status for automation",
        why: `shared gateway automation: ${decision}`,
        target: { gatewayId },
        preActionStatus: { updatedAt: expectedUpdatedAt, automationSequence: automationState.expectedSequence },
        mutation: { kind: "scale-shared-member", gatewayId, decision, toDesiredStatus: transition.to },
        action: async () => store.transaction({ label: "admin.shared-pool.desired-status" }, async (transaction) => {
          const at = now();
          await assertAutomationSequence(transaction, automationState.expectedSequence);
          const root = sharedPoolMember(await transaction.gateways.roots.get(gatewayId), gatewayId);
          if (root.updatedAt !== expectedUpdatedAt) throw new PreconditionFailed(`gateway ${gatewayId} changed since it was read`);
          if (deps.observeNativeReturnSharedDrains && decision !== "begin-drain" && await isNativeReturnDrainPairProtected(transaction, gatewayId, "source")) {
            throw new PreconditionFailed(`gateway ${gatewayId} has an active Native return drain`);
          }
          const fromDesiredStatus = root.desiredStatus as GatewayDesiredStatus;
          if (!(transition.from as readonly string[]).includes(fromDesiredStatus)) {
            throw new PreconditionFailed(`gateway ${gatewayId} is ${fromDesiredStatus}; ${decision} needs ${transition.from.join(" or ")}`);
          }
          await assertAssignmentCount(transaction, gatewayId, body.expectedAssignmentCount);
          const sequence = (automationState.expectedSequence ?? 0) + 1;
          const operationId = `shared-pool-scale-${String(sequence).padStart(8, "0")}`;
          if ((await transaction.journal.operations.get(operationId)) !== null) {
            throw new Error(`shared pool scaler operation ${operationId} already exists`);
          }
          await transaction.gateways.roots.patch(gatewayId, {
            desiredStatus: transition.to,
            updatedAt: at,
            updatedBy: SHARED_POOL_SCALER_CREATOR,
          }, { updatedAt: root.updatedAt });
          await transaction.journal.operations.create({
            id: operationId,
            kind: "scale-shared-member",
            status: "succeeded",
            origin: "automatic",
            createdBy: SHARED_POOL_SCALER_CREATOR,
            createdAt: at,
            startedAt: at,
            completedAt: at,
            lastProgressAt: at,
            gatewayId,
            input: { gatewayId, fromDesiredStatus, toDesiredStatus: transition.to, source: SHARED_POOL_AUTOMATION_SOURCE, decision },
            output: { desiredStatus: transition.to },
            steps: [],
          });
          await writeAutomationState(transaction, automationState, at, {
            operationId,
            gatewayId,
            fromDesiredStatus,
            toDesiredStatus: transition.to,
            decision,
          });
          return { gatewayId, fromDesiredStatus, toDesiredStatus: transition.to, operationId, automationSequence: sequence };
        }),
      }), 200);
    } catch (error) {
      next(error);
    }
  });

  router.post("/shared-gateways/:id/retire", async (req, res, next) => {
    try {
      const gatewayId = req.params.id as string;
      const body = (req.body ?? {}) as Record<string, unknown>;
      const { expectedAutomationSequence, expectedUpdatedAt } = body;
      if (expectedAutomationSequence !== null && !isNonNegativeInteger(expectedAutomationSequence)) {
        res.status(400).json({ error: "expectedAutomationSequence must be null or a non-negative integer" });
        return;
      }
      if (!isNonNegativeInteger(expectedUpdatedAt)) {
        res.status(400).json({ error: "expectedUpdatedAt is required" });
        return;
      }
      const operationId = `shared-pool-retire-${gatewayId}`;
      await settle(res, () => journal({
        req,
        what: "retire shared gateway for automation",
        why: "shared gateway automation: retire-member",
        target: { gatewayId },
        preActionStatus: { updatedAt: expectedUpdatedAt, automationSequence: expectedAutomationSequence },
        mutation: { kind: "retire-gateway", gatewayId, addedBy: "automation" },
        action: async () => {
          const at = now();
          let fromDesiredStatus: string | null = null;
          await claimGatewayRetirementInStore({
            store,
            gatewayId,
            operationId,
            now: at,
            updatedBy: SHARED_POOL_SCALER_CREATOR,
            operation: {
              kind: "retire-gateway",
              status: "pending",
              origin: "automatic",
              createdBy: SHARED_POOL_SCALER_CREATOR,
              createdAt: at,
              startedAt: null,
              completedAt: null,
              gatewayId,
              steps: [],
              input: { gatewayId, source: SHARED_POOL_AUTOMATION_SOURCE },
            },
            claimGuard: async ({ transaction, root }) => {
              await assertAutomationSequence(transaction, expectedAutomationSequence);
              sharedPoolMember(await transaction.gateways.roots.get(gatewayId), gatewayId);
              if (root.updatedAt !== expectedUpdatedAt) throw new PreconditionFailed(`gateway ${gatewayId} changed since it was read`);
              if (deps.observeNativeReturnSharedDrains && await isNativeReturnDrainPairProtected(transaction, gatewayId, "replacement")) {
                throw new PreconditionFailed(`gateway ${gatewayId} is the replacement for an active Native return drain`);
              }
              await assertAssignmentCount(transaction, gatewayId, body.expectedAssignmentCount);
              fromDesiredStatus = root.desiredStatus;
            },
          });
          return { gatewayId, fromDesiredStatus, toDesiredStatus: "retired", operationId };
        },
      }), 202);
    } catch (error) {
      next(error);
    }
  });

  router.post("/shared-gateways/replacements/:sourceGatewayId/finish", async (req, res, next) => {
    try {
      const sourceGatewayId = req.params.sourceGatewayId as string;
      const body = (req.body ?? {}) as Record<string, unknown>;
      const { departedGatewayId, expectedAutomationSequence } = body;
      if (typeof departedGatewayId !== "string" || departedGatewayId === "" || !isNonNegativeInteger(expectedAutomationSequence)) {
        res.status(400).json({ error: "departedGatewayId and expectedAutomationSequence are required" });
        return;
      }
      await settle(res, () => journal({
        req,
        what: "finish shared gateway replacement for automation",
        why: "shared gateway automation: finish-replacement",
        target: { gatewayId: sourceGatewayId },
        preActionStatus: { automationSequence: expectedAutomationSequence },
        mutation: { kind: "finish-shared-gateway-replacement", sourceGatewayId, departedGatewayId },
        action: async () => store.transaction({ label: "admin.shared-pool.finish-replacement" }, (transaction) =>
          finishReplacement(transaction, { sourceGatewayId, departedGatewayId, expectedAutomationSequence, now: now() })),
      }), 200);
    } catch (error) {
      next(error);
    }
  });

  router.post("/shared-gateways/:id/add-operations/:operationId/complete", async (req, res, next) => {
    try {
      const gatewayId = req.params.id as string;
      const operationId = req.params.operationId as string;
      const controllerStartedAt = deps.controllerStartedAt;
      if (controllerStartedAt === undefined) {
        res.status(501).json({ error: "this fleet controller does not report its start time" });
        return;
      }
      const outcome = await journal({
        req,
        what: "complete interrupted shared gateway add",
        why: "shared gateway runtime is serving and ready on the image it was added with",
        target: { gatewayId, operationId },
        preActionStatus: { status: "running" },
        mutation: { kind: "complete-shared-gateway-add", gatewayId, operationId },
        classifyResult: outcomeResult,
        action: () => store.transaction({ label: "admin.shared-pool.complete-add" }, (transaction) =>
          completeHealthyAdd(transaction, { gatewayId, operationId, controllerStartedAt, now: now() })),
      });
      if (outcome.ok) res.json(outcome.value);
      else res.status(outcome.status).json(outcome.body);
    } catch (error) {
      next(error);
    }
  });
}

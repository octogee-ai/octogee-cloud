import { freshBuilderInput, freshBuilderRoot } from "./lib/fresh-builder-image.js";
import { expiredRebuildPreparationRetirementId } from "./lib/rebuild-source-retirement.js";
import { createHash } from "node:crypto";
import { PARKED_DURABLE_REBUILD_ROLLBACK_FENCE, durableRebuildAllowsSourceHome, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "@octogee/core/durable-user-rebuild";
import { HELD_NATIVE_OFFLINE_SOURCE_FENCE_KIND } from "@octogee/core/fleet-state";
import { isDeepStrictEqual } from "node:util";
import { rearmRestoredHomeForDemand, restoreArchivedHome } from "./lib/archived-home-restore.js";
import { GUEST_RELEASE_MODE, finishParkedGatewayPrewarm, parkedPrewarmInput, readActiveParkedPrewarm, readRetainedGuestDisks, sameGuestImageRef } from "@octogee/core/isolated-gateway-lifecycle";
import {
  MissingRecordError,
  type PlatformUserRecord,
  type ClearField,
  type FleetRegistryPatch,
  type FleetRegistryVmFields,
  type FleetRegistryVmHome,
  type GatewayRoot,
  type PlatformStateRepositories,
  type PlatformStateStore,
} from "@octogee/core/platform-state";
import {
  gatewayVmInstanceName,
  resolveGatewayRuntime,
  homeCheckpointOutstanding,
  isGatewayVmBootRecoverySample,
  sameHomeCheckpoint,
  type GatewayVmHomeCheckpoint,
  type RetainedUserHome,
  isGatewayVmBootDiskType,
  isGatewayVmDesktop,
  isGatewayVmPreemptionNotice,
  type GatewayVmBootDiskType,
  type GatewayVmDesktop,
  type GatewayVmHomeState,
  type GatewayVmParkedCheckpoint,
  type GatewayVmSpec,
  type GatewayVmState,
  type GatewayVmStopReason,
} from "@octogee/shared/types/glm";
import type { BindGatewayVmInput, CreateGatewayVmInput, GatewayVmClient, GatewayVmDescription } from "./lib/compute-vm.js";
import { COMPUTER_HOME_RESTORE_METADATA_KEY, hasVmIdentity, warmVmPoolSize } from "./lib/compute-vm.js";
import {
  HOME_CHECKPOINT_POLL_MS,
  HOME_CHECKPOINT_TIMEOUT_MS,
  awaitHomeCheckpoint,
  homeCheckpointCompletedAt,
  readHomeCheckpointCompletedAt,
} from "./lib/home-checkpoint.js";
import { readRetainedUserHome, recordRetainedUserHome, readHomeRecovery, readParkedVm, releaseParkedVm, writeParkedVm } from "./lib/parked-vm.js";
import { RetainedBootSchedulerLineageError, selectRetainedBootImage, type RetainedBootImage } from "./lib/retained-boot-image.js";
import { occupiedVmZones, spreadZones } from "./vm-placement.js";
import { assertVmRecoveryFence, finishVmRecovery } from "./lib/vm-recovery-fence.js";

export const STOPPED_STATUSES: ReadonlySet<string> = new Set(["TERMINATED", "STOPPED"]);
export const PARKED_STATUSES: ReadonlySet<string> = new Set([...STOPPED_STATUSES, "SUSPENDED"]);
const TRANSITIONAL_STATUSES = new Set(["STOPPING", "SUSPENDING"]);
const FLEET_CONTROLLER_STOP_REASONS = new Set<GatewayVmStopReason>(["idle", "operator"]);
const VM_CREATION_RETRY_MS = 30_000;

export interface VmLifecycleDeps {
  computeProjectId?: string;
  store: PlatformStateStore;
  vm: GatewayVmClient;
  environment: string;
  vmSpec: GatewayVmSpec;
  readDesiredStatus: (gatewayId: string) => Promise<string | null>;
  journalBootUpgrade: (input: { gatewayId: string; ownerUid: string; instanceId: string; imageId: string }, work: (assertAuthority: () => Promise<void>) => Promise<void>) => Promise<void>;
  resolveBridge: () => Promise<string>;
  reconcileRoutes: () => Promise<void>;
  wait: (ms: number) => Promise<void>;
  disposableParking?: boolean;
  warmPoolSize?: number;
  homeCheckpointTimeoutMs?: number;
  homeCheckpointPollMs?: number;
  onVmRuntimeSettled: (gatewayId: string) => void;
  now: () => number;
  log: (msg: string) => void;
}

export interface ParkVmOptions {
  awaitHomeCheckpoint?: boolean;
}

export interface VmLifecycle {
  readDeploymentPrerequisiteError(gatewayId: string): Promise<string | null>;
  ensureVm(gatewayId: string, image: string, ownerUid: string | undefined, bridge: string): Promise<GatewayVmState>;
  parkVm(gatewayId: string, opts?: ParkVmOptions): Promise<GatewayVmState | null>;
  pauseVm(gatewayId: string, defer?: boolean, ownerUid?: string): Promise<boolean>;
  assertVmPauseNotPending(gatewayId: string, ownerUid?: string): void;
  recoverUnreachable(gatewayId: string): Promise<void>;
  deleteVm(ownerUid: string): Promise<boolean>;
  replaceStoppedVm(gatewayId: string, operationId: string, assertAuthority: () => Promise<void>, options?: { forceOwnerUid: string; expectedInstanceId: string }): Promise<Record<string, unknown>>;
  detectPreemption(gatewayId: string, sinceMs: number): Promise<string | null>;
  ensureWarmStandbyPool(image: string, opts?: { targetSize?: number }): Promise<{ existing: number; created: number }>;
}

type ParkedVmState = GatewayVmState & { parkedCheckpoint: GatewayVmParkedCheckpoint };
interface ReplacementOptions { boot?: boolean; expectedImageId?: string; forceOwnerUid?: string; expectedInstanceId?: string; preserveSuspension?: boolean }

const CLEAR: ClearField = { clear: true };

export type VmHomeObservation = { readonly [K in keyof GatewayVmHomeState]?: GatewayVmHomeState[K] | ClearField };
export type VmObservation = Omit<FleetRegistryPatch, "vmHome"> & { readonly vmHome?: VmHomeObservation };

const CLEARED_HOME_REQUESTS: VmHomeObservation = { checkpointRequestedAt: CLEAR, parkRequestedAt: CLEAR, checkpointAcknowledgedAt: CLEAR };

function isClearField(value: unknown): value is ClearField {
  return typeof value === "object" && value !== null && (value as { clear?: unknown }).clear === true;
}

function observedVmHome(current: FleetRegistryVmHome | undefined, observed: VmHomeObservation): FleetRegistryVmHome {
  const home: Record<string, unknown> = { ...current };
  for (const [field, value] of Object.entries(observed)) {
    if (value === undefined) continue;
    if (isClearField(value)) delete home[field];
    else home[field] = value;
  }
  return home;
}

export async function recordVmObservation(
  deps: Pick<VmLifecycleDeps, "store" | "log">,
  gatewayId: string,
  observation: VmObservation,
  what: string,
  expectedInstanceId?: string | null,
): Promise<boolean> {
  const recorded = await deps.store.transaction({ label: "vm-computer.record-observation" }, async (tx) => {
    const current = await tx.fleetRegistry.get(gatewayId);
    if (!current) return false;
    if (expectedInstanceId !== undefined && current.vm?.instanceId !== expectedInstanceId) {
      throw new Error(`gateway ${gatewayId}: VM identity changed before recording ${what}`);
    }
    const { vmHome, ...fields } = observation;
    await tx.fleetRegistry.patch(
      gatewayId,
      vmHome === undefined ? fields : { ...fields, vmHome: observedVmHome(current.vmHome, vmHome) },
      { revision: current.revision },
    );
    return true;
  });
  if (!recorded) deps.log(`[vm-gateway-runtime] ${gatewayId}: runtime record is gone; dropped the ${what} observation instead of re-creating it`);
  return recorded;
}

export function clearReplacedVm(deps: Pick<VmLifecycleDeps, "store" | "log">, gatewayId: string): Promise<boolean> {
  return recordVmObservation(deps, gatewayId, { vm: null, vmInstance: CLEAR, vmHome: CLEARED_HOME_REQUESTS }, "replacement");
}

function stateFrom(
  description: GatewayVmDescription,
  now: number,
  stopReason: GatewayVmStopReason | null,
): GatewayVmState {
  return {
    instanceName: description.name,
    zone: description.zone,
    instanceId: description.instanceId,
    internalIp: description.internalIp,
    status: description.status,
    startedAt: description.lastStartedAt,
    provisioningModel: description.provisioningModel,
    stopReason,
    updatedAt: now,
  };
}

export function ownerVmLabels(environment: string, ownerUid: string): Record<string, string> {
  return {
    "octogee-owner-uid": ownerUid.toLowerCase(),
    "octogee-environment": environment,
    purpose: "octogee-computer",
  };
}

export const REBUILD_VM_PURPOSE = "octogee-rebuild-candidate";

function rebuildVmLabels(environment: string, ownerUid: string): Record<string, string> {
  return { ...ownerVmLabels(environment, ownerUid), purpose: REBUILD_VM_PURPOSE };
}

export function rebuildVmName(environment: string, ownerUid: string, gatewayId: string): string {
  const suffix = createHash("sha256").update(JSON.stringify([ownerUid, gatewayId])).digest("hex").slice(0, 24);
  return gatewayVmInstanceName(environment, `rebuild-${suffix}`);
}

function boundElsewhere(description: GatewayVmDescription, gatewayId: string): boolean {
  return description.gatewayId !== null && description.gatewayId !== gatewayId;
}

function vmIdentityPrerequisiteError(description: GatewayVmDescription, email: string): string | null {
  if (hasVmIdentity(description, email) || PARKED_STATUSES.has(description.status)) return null;
  return `VM ${description.name}: identity scopes are outdated; pause and resume the gateway through Admin to repair them`;
}

function needsPark(description: GatewayVmDescription): boolean {
  return !PARKED_STATUSES.has(description.status) && !TRANSITIONAL_STATUSES.has(description.status);
}

function verifiedStoppedVm(before: GatewayVmDescription, after: GatewayVmDescription | null, statuses = STOPPED_STATUSES): GatewayVmDescription {
  if (!after || !before.instanceId || after.instanceId !== before.instanceId
    || after.name !== before.name || after.zone !== before.zone
    || !statuses.has(after.status) || after.gatewayId !== before.gatewayId
    || after.metadata["octogee-owner-uid"] !== before.metadata["octogee-owner-uid"]
    || ["octogee-owner-uid", "octogee-environment", "purpose"].some(key => after.labels[key] !== before.labels[key])) {
    throw new Error(`VM ${before.name}: operation requires the same verified stopped VM`);
  }
  return after;
}

function sameObservation(recorded: GatewayVmState, description: GatewayVmDescription, stopReason: GatewayVmStopReason | null): boolean {
  return recorded.status === description.status
    && recorded.internalIp === description.internalIp
    && recorded.instanceId === description.instanceId
    && recorded.provisioningModel === description.provisioningModel
    && (recorded.startedAt ?? null) === description.lastStartedAt
    && (recorded.stopReason ?? null) === stopReason;
}

function parkedCheckpointFrom(home: Partial<GatewayVmHomeState> | undefined): GatewayVmParkedCheckpoint {
  const requestedAt = typeof home?.parkRequestedAt === "number" ? home.parkRequestedAt : null;
  const completedAt = homeCheckpointCompletedAt(home);
  const fresh = requestedAt !== null && completedAt !== null && !homeCheckpointOutstanding({ ...home, checkpointRequestedAt: requestedAt });
  return { outcome: fresh ? "fresh" : "stale", requestedAt, completedAt };
}

export class VmCreationPendingError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "VmCreationPendingError";
  }
}

export class VmPausePendingError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "VmPausePendingError";
  }
}

interface VmCreation {
  gatewayId: string;
  ownerUid: string;
  instanceName: string;
  inserted: Promise<void>;
  failure?: unknown;
}

export class FinalHomeCheckpointPendingError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "FinalHomeCheckpointPendingError";
  }
}

function staleAtBound(
  deps: VmLifecycleDeps,
  gatewayId: string,
  description: GatewayVmDescription,
  requestedAt: number,
  completedAt: number | null,
): GatewayVmParkedCheckpoint {
  const timeoutMs = deps.homeCheckpointTimeoutMs ?? HOME_CHECKPOINT_TIMEOUT_MS;
  deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: ${description.name} did not complete its final home checkpoint within ${timeoutMs}ms; parking stale (last checkpoint ${completedAt ?? "never"})`);
  return { outcome: "stale", requestedAt, completedAt };
}

function reusableParkRequest(home: Partial<GatewayVmHomeState> | undefined, description: GatewayVmDescription): number | null {
  const requestedAt = home?.parkRequestedAt;
  if (typeof requestedAt !== "number" || home?.checkpointRequestedAt !== requestedAt) return null;
  return description.lastStartedAt !== null && requestedAt < description.lastStartedAt ? null : requestedAt;
}

function completedParkCheckpoint(home: Partial<GatewayVmHomeState> | undefined, description: GatewayVmDescription, requestedAt: number): number | null {
  const completedAt = homeCheckpointCompletedAt(home);
  return completedAt !== null && home?.checkpointRequestedAt === requestedAt
    && (home.lastCheckpoint?.instanceId === undefined || home.lastCheckpoint.instanceId === description.instanceId)
    && !homeCheckpointOutstanding({ ...home, checkpointRequestedAt: requestedAt }) ? completedAt : null;
}

async function finalHomeCheckpoint(
  deps: VmLifecycleDeps,
  gatewayId: string,
  description: GatewayVmDescription,
  home: Partial<GatewayVmHomeState> | undefined,
  opts: ParkVmOptions,
): Promise<GatewayVmParkedCheckpoint> {
  const timeoutMs = deps.homeCheckpointTimeoutMs ?? HOME_CHECKPOINT_TIMEOUT_MS;
  let requestedAt = reusableParkRequest(home, description);
  if (requestedAt === null) {
    requestedAt = deps.now();
    await recordVmObservation(deps, gatewayId, { vmHome: { checkpointRequestedAt: requestedAt, parkRequestedAt: requestedAt } }, "park request");
    deps.log(`[vm-gateway-runtime] ${gatewayId}: requested the final home checkpoint of ${description.name} before parking; waiting up to ${timeoutMs}ms`);
  }
  const completed = completedParkCheckpoint(home, description, requestedAt);
  if (completed !== null) return { outcome: "fresh", requestedAt, completedAt: completed };
  const completedAt = homeCheckpointCompletedAt(home);
  if (opts.awaitHomeCheckpoint) {
    const result = await awaitHomeCheckpoint(
      {
        readHomeCheckpointCompletedAt: async (id) => {
          const home = (await deps.store.fleetRegistry.get(id))?.vmHome;
          return home?.checkpointRequestedAt === requestedAt && home?.lastCheckpoint?.instanceId === description.instanceId
            ? readHomeCheckpointCompletedAt(deps.store, id) : null;
        },
        wait: deps.wait,
        now: deps.now,
        timeoutMs,
        pollMs: deps.homeCheckpointPollMs ?? HOME_CHECKPOINT_POLL_MS,
      },
      { gatewayId, requestedAt },
    );
    if (result.outcome === "completed") return { outcome: "fresh", requestedAt, completedAt: result.completedAt };
    return staleAtBound(deps, gatewayId, description, requestedAt, await readHomeCheckpointCompletedAt(deps.store, gatewayId));
  }
  if (deps.now() - requestedAt >= timeoutMs) return staleAtBound(deps, gatewayId, description, requestedAt, completedAt);
  throw new FinalHomeCheckpointPendingError(`VM ${description.name} is taking its final home checkpoint (requested at ${requestedAt}); parking on a later converge`);
}

function nonEmptyString(value: unknown): string | null {
  return typeof value === "string" && value.length > 0 ? value : null;
}

function parkedVmOwner(data: VmRuntimeFields | undefined, description: GatewayVmDescription): string | null {
  const stamped = data?.vmInstance?.ownerUid;
  return nonEmptyString(stamped) ?? nonEmptyString(description.metadata["octogee-owner-uid"]);
}

async function recordParkedVm(
  deps: VmLifecycleDeps,
  gatewayId: string,
  ownerUid: string | null,
  parked: ParkedVmState,
  data: VmRuntimeFields | undefined,
): Promise<void> {
  if (!ownerUid) {
    deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: parked ${parked.instanceName} without an owner; it is not replaceable while parked`);
    return;
  }
  await writeParkedVm(deps.store, ownerUid, {
    instanceName: parked.instanceName,
    zone: parked.zone,
    instanceId: parked.instanceId,
    gatewayId,
    parkedAt: parked.updatedAt,
    checkpoint: parked.parkedCheckpoint,
    bootRecovery: data?.vmBootRecovery as import("@octogee/shared/types/glm").UserParkedVm["bootRecovery"],
    vmSpec: data?.vmSpec,
  });
}

export interface VmInstanceSource {
  gatewayId: string;
  ownerUid: string;
  spec: GatewayVmSpec;
  environment: string;
  image: string;
  bridgeIp: string;
}

export const COMPUTER_DESKTOP_METADATA_KEY = "octogee-computer-desktop";

export function vmSpecDesktop(recorded: Partial<GatewayVmSpec> | undefined, configured: GatewayVmSpec): GatewayVmDesktop {
  if (!recorded) return configured.desktop;
  if (recorded.desktop === undefined) return "omarchy";
  if (!isGatewayVmDesktop(recorded.desktop)) throw new Error(`gateway vmSpec names an unknown desktop ${String(recorded.desktop)}`);
  return recorded.desktop;
}

function recordedBootDiskType(recorded: Partial<GatewayVmSpec>): GatewayVmBootDiskType {
  if (recorded.bootDiskType === undefined) return "pd-ssd";
  if (!isGatewayVmBootDiskType(recorded.bootDiskType)) throw new Error(`gateway vmSpec names an unknown boot disk type ${String(recorded.bootDiskType)}`);
  return recorded.bootDiskType;
}

function bootedDesktop(description: GatewayVmDescription): GatewayVmDesktop {
  const desktop = description.metadata[COMPUTER_DESKTOP_METADATA_KEY];
  if (desktop === undefined) return "omarchy";
  if (!isGatewayVmDesktop(desktop)) throw new Error(`VM ${description.name}: unknown ${COMPUTER_DESKTOP_METADATA_KEY} ${desktop}`);
  return desktop;
}

export function gatewayVmInstanceInput(source: VmInstanceSource): CreateGatewayVmInput {
  return {
    instanceName: gatewayVmInstanceName(source.environment, source.ownerUid),
    ...source.spec,
    labels: {
      "octogee-gateway-id": source.gatewayId.toLowerCase(),
      ...ownerVmLabels(source.environment, source.ownerUid),
    },
    metadata: {
      "gateway-id": source.gatewayId,
      "octogee-owner-uid": source.ownerUid,
      "octogee-environment": source.environment,
      "gateway-image": source.image,
      "octogee-api-url": `http://${source.bridgeIp}:3001`,
      [COMPUTER_DESKTOP_METADATA_KEY]: source.spec.desktop,
    },
  };
}

function recordedSpecInConfiguredZones(recorded: GatewayVmSpec | undefined, configured: GatewayVmSpec): GatewayVmSpec {
  if (!recorded) return configured;
  const { machineType, imageFamily, imageProject, diskSizeGb, homeDiskSizeGb, provisioningModel, serviceAccountEmail, subnetwork } = recorded;
  const bootDiskType = recordedBootDiskType(recorded);
  return {
    zones: configured.zones,
    machineType, imageFamily, ...(imageProject ? { imageProject } : {}), diskSizeGb, bootDiskType, homeDiskSizeGb, provisioningModel,
    desktop: vmSpecDesktop(recorded, configured), serviceAccountEmail, subnetwork,
  };
}

function bindingOf(input: CreateGatewayVmInput): BindGatewayVmInput {
  return { labels: input.labels, metadata: input.metadata };
}

type VmRuntimeFields = FleetRegistryVmFields;
interface VmRecord { data: VmRuntimeFields | undefined; vm: GatewayVmState | null }

async function readVmRecord(state: Pick<PlatformStateRepositories, "fleetRegistry">, gatewayId: string): Promise<VmRecord> {
  const data = (await state.fleetRegistry.get(gatewayId)) ?? undefined;
  return { data, vm: data?.vm ?? null };
}

async function readVmDeploymentPrerequisiteError(deps: VmLifecycleDeps, gatewayId: string): Promise<string | null> {
  const { data, vm } = await readVmRecord(deps.store, gatewayId);
  let description = vm ? await deps.vm.describe(vm.instanceName, vm.zone) : null;
  if (!description) {
    const ownerUid = nonEmptyString((await deps.store.gateways.roots.get(gatewayId))?.ownerUid);
    if (!ownerUid) return `gateway ${gatewayId}: a gce-vm isolated gateway needs an owner`;
    description = readDurableRebuildCandidateHome(data)
      ? await deps.vm.find(rebuildVmName(deps.environment, ownerUid, gatewayId))
      : await deps.vm.findByLabels(ownerVmLabels(deps.environment, ownerUid));
  }
  if (!description || description.status === "STOPPING") return null;
  const spec = data?.vmSpec ?? deps.vmSpec;
  return vmIdentityPrerequisiteError(description, spec.serviceAccountEmail);
}

async function externalStopCause(
  deps: VmLifecycleDeps,
  gatewayId: string,
  description: GatewayVmDescription,
  recorded: GatewayVmState,
): Promise<string> {
  let preemptedAt: number | null = null;
  try {
    preemptedAt = await deps.vm.lastPreemptedAt(description.name, description.zone);
  } catch (err) {
    deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: could not read Compute preemptions of ${description.name}: ${err instanceof Error ? err.message : String(err)}`);
  }
  if (preemptedAt !== null && preemptedAt >= recorded.updatedAt) {
    return `was preempted by Compute at ${new Date(preemptedAt).toISOString()} -> ${description.status}`;
  }
  if (recorded.stopReason === "preempted") return `was preempted by Compute -> ${description.status}`;
  return `was already ${description.status} (stopped outside the fleet controller)`;
}

function announcedPreemptionAt(data: VmRuntimeFields | undefined, vm: GatewayVmState, sinceMs: number): number | null {
  const notice = data?.vmPreemption;
  if (!isGatewayVmPreemptionNotice(notice) || notice.instanceId !== vm.instanceId) return null;
  return notice.announcedAt >= sinceMs ? notice.announcedAt : null;
}

async function detectVmPreemption(deps: VmLifecycleDeps, gatewayId: string, sinceMs: number): Promise<string | null> {
  const { data, vm } = await readVmRecord(deps.store, gatewayId);
  if (resolveGatewayRuntime(data?.runtime) !== "gce-vm" || !vm) return null;
  const announcedAt = announcedPreemptionAt(data, vm, sinceMs);
  if (announcedAt !== null) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${vm.instanceName} announced its preemption at ${new Date(announcedAt).toISOString()}, during work that started at ${new Date(sinceMs).toISOString()}`);
    return vm.instanceName;
  }
  const preemptedAt = await deps.vm.lastPreemptedAt(vm.instanceName, vm.zone);
  if (preemptedAt === null || preemptedAt < sinceMs) return null;
  deps.log(`[vm-gateway-runtime] ${gatewayId}: Compute preempted ${vm.instanceName} at ${new Date(preemptedAt).toISOString()}, during work that started at ${new Date(sinceMs).toISOString()}`);
  return vm.instanceName;
}

function errorMessage(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

async function suspendOrStop(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription): Promise<"suspended" | "stopped"> {
  try {
    await deps.vm.suspend(description.name, description.zone);
    return "suspended";
  } catch (err) {
    deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: could not suspend ${description.name} (${errorMessage(err)}); stopping it instead`);
  }
  await deps.vm.stop(description.name, description.zone);
  return "stopped";
}

async function stopSuspendedVm(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription, purpose: string): Promise<GatewayVmDescription> {
  if (description.status !== "SUSPENDED") return description;
  await deps.vm.stop(description.name, description.zone);
  const stopped = verifiedStoppedVm(description, await deps.vm.describe(description.name, description.zone));
  deps.log(`[vm-gateway-runtime] ${gatewayId}: stopped suspended ${description.name} to ${purpose} -> ${stopped.status}`);
  return stopped;
}

interface StopOnPark {
  operationId: string;
  reason: string;
  claimedAt?: number;
}

function readStopOnPark(data: VmRuntimeFields | undefined | null): StopOnPark | null {
  const value = data?.vmStopOnPark as Partial<StopOnPark> | undefined;
  if (value === undefined) return null;
  if (typeof value?.operationId !== "string" || !value.operationId || typeof value.reason !== "string" ||
      (value.claimedAt !== undefined && typeof value.claimedAt !== "number")) {
    throw new Error("vmStopOnPark request is malformed");
  }
  return { operationId: value.operationId, reason: value.reason, ...(value.claimedAt === undefined ? {} : { claimedAt: value.claimedAt }) };
}

async function recordAwakeVm(
  deps: VmLifecycleDeps,
  gatewayId: string,
  record: FleetRegistryPatch,
): Promise<void> {
  const outcome = await deps.store.transaction({ label: "vm-computer.record-awake" }, async (tx) => {
    const [runtime, root] = await Promise.all([tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId)]);
    if (!runtime) throw new MissingRecordError({ aggregate: "fleet-registry", key: gatewayId });
    const stop = readStopOnPark(runtime);
    const writer = stop ? await tx.journal.operations.get(stop.operationId) : null;
    const stale = stop !== null && stop.claimedAt === undefined && root?.desiredStatus === "running" && writer?.status !== "running";
    await tx.fleetRegistry.patch(gatewayId, { ...record, ...(stale ? { vmStopOnPark: CLEAR } : {}) }, { revision: runtime.revision });
    return stop ? { stop, stale } : null;
  });
  if (!outcome) return;
  deps.log(outcome.stale
    ? `[vm-gateway-runtime] ${gatewayId}: cleared the leftover stop request of ${outcome.stop.operationId} on wake (${outcome.stop.reason})`
    : `[vm-gateway-runtime] ${gatewayId}: kept the stop request of ${outcome.stop.operationId}; it is claimed, its return is running, or the gateway is no longer running`);
}

async function claimStopOnPark(deps: VmLifecycleDeps, gatewayId: string, stopFor: StopOnPark): Promise<boolean> {
  return deps.store.transaction({ label: "vm-computer.claim-stop-on-park" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(gatewayId);
    const current = readStopOnPark(runtime);
    if (!runtime || current?.operationId !== stopFor.operationId) return false;
    if (current.claimedAt === undefined) {
      await tx.fleetRegistry.patch(gatewayId, { vmStopOnPark: { ...current, claimedAt: deps.now() } }, { revision: runtime.revision });
    }
    return true;
  });
}

async function releaseConfirmedStop(deps: VmLifecycleDeps, gatewayId: string, stopFor: StopOnPark): Promise<void> {
  await deps.store.transaction({ label: "vm-computer.release-stop-on-park" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(gatewayId);
    if (!runtime || readStopOnPark(runtime)?.operationId !== stopFor.operationId) return;
    await tx.fleetRegistry.patch(gatewayId, { vmStopOnPark: CLEAR }, { revision: runtime.revision });
  });
}

async function parkNow(
  deps: VmLifecycleDeps,
  gatewayId: string,
  description: GatewayVmDescription,
  stopFor: StopOnPark | undefined,
): Promise<{ description: GatewayVmDescription; verb: string; parkedHere: boolean }> {
  const status = description.status;
  const wouldStop = stopFor !== undefined && (status === "SUSPENDED" || needsPark(description));
  if (wouldStop && !await claimStopOnPark(deps, gatewayId, stopFor)) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: the stop request of ${stopFor.operationId} was withdrawn; parking normally`);
    return parkNow(deps, gatewayId, description, undefined);
  }
  if (stopFor && status === "SUSPENDED") {
    const stopped = await stopSuspendedVm(deps, gatewayId, description, `satisfy ${stopFor.operationId} (${stopFor.reason})`);
    await releaseConfirmedStop(deps, gatewayId, stopFor);
    return { description: stopped, verb: "stopped", parkedHere: true };
  }
  if (!needsPark(description)) return { description, verb: status === "SUSPENDED" ? "suspended" : "stopped", parkedHere: false };
  if (stopFor) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: stopping ${description.name} instead of suspending it for ${stopFor.operationId}: ${stopFor.reason}`);
    await deps.vm.stop(description.name, description.zone);
    const stopped = verifiedStoppedVm(description, await deps.vm.describe(description.name, description.zone));
    await releaseConfirmedStop(deps, gatewayId, stopFor);
    return { description: stopped, verb: "stopped", parkedHere: true };
  }
  const verb = await suspendOrStop(deps, gatewayId, description);
  return { description: verifiedStoppedVm(description, await deps.vm.describe(description.name, description.zone), PARKED_STATUSES), verb, parkedHere: true };
}

async function parkVmInstance(
  deps: VmLifecycleDeps,
  gatewayId: string,
  described: GatewayVmDescription,
  recorded: GatewayVmState,
  park: { reason: GatewayVmStopReason; note?: string; stopFor?: StopOnPark },
): Promise<GatewayVmState> {
  const { reason, note = "", stopFor } = park;
  const { description: parkedDescription, verb, parkedHere } = await parkNow(deps, gatewayId, described, stopFor);
  const description = verifiedStoppedVm(described, parkedDescription, PARKED_STATUSES);
  const fleetControllerPark = parkedHere || (recorded.stopReason !== null && FLEET_CONTROLLER_STOP_REASONS.has(recorded.stopReason));
  const what = fleetControllerPark
    ? `${verb} ${description.name} for ${reason} -> ${description.status}`
    : `${description.name} ${await externalStopCause(deps, gatewayId, description, recorded)}; parked for ${reason}`;
  deps.log(`[vm-gateway-runtime] ${gatewayId}: ${what}; boot and home disks retained${note}`);
  const sameStoppedGeneration = !parkedHere && PARKED_STATUSES.has(recorded.status ?? "")
    && recorded.instanceId === description.instanceId && (description.lastStartedAt === null || description.lastStartedAt <= recorded.updatedAt);
  return stateFrom(description, sameStoppedGeneration ? recorded.updatedAt : deps.now(), reason);
}

async function assertVmUnbound(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription): Promise<void> {
  if (!description.instanceId) return;
  const holder = await deps.store.fleetRegistry.findByVmInstanceId(description.instanceId);
  if (holder && holder.gatewayId !== gatewayId) {
    throw new Error(`VM ${description.name} is still recorded by gateway ${holder.gatewayId}; waiting for its retirement to finish`);
  }
}

async function requireHomeRecovery(deps: VmLifecycleDeps, input: { gatewayId: string; ownerUid: string; data: VmRuntimeFields | undefined; description: GatewayVmDescription | null }): Promise<GatewayVmHomeCheckpoint | null> {
  const { gatewayId, ownerUid, data, description } = input;
  const parked = await readParkedVm(deps.store, ownerUid);
  const recovery = await readHomeRecovery(deps.store, ownerUid);
  if (parked?.disposable && !recovery) throw new Error(`User ${ownerUid}: disposable home recovery checkpoint is missing`);
  const required = data?.vmHome?.restoreCheckpoint;
  if (recovery && description?.instanceId !== recovery.instanceId && (!required || !sameHomeCheckpoint(required, recovery))) {
    const transferred = await recordVmObservation(deps, gatewayId, {
      vmHome: { ...CLEARED_HOME_REQUESTS, restoreCheckpoint: recovery },
    }, "required home restore");
    if (!transferred) throw new Error(`gateway ${gatewayId}: cannot persist the required home restore`);
  }
  return recovery;
}

async function recordVmHome(deps: VmLifecycleDeps, input: { gatewayId: string; ownerUid: string;
  description: GatewayVmDescription; retainedHome: RetainedUserHome | null; recovery: GatewayVmHomeCheckpoint | null }): Promise<RetainedUserHome> {
    const { gatewayId, ownerUid, description, retainedHome, recovery } = input;
    const home = await deps.vm.retainHome(description.name, description.zone, ownerUid);
    if (!recovery || description.instanceId === recovery.instanceId || retainedHome) {
      await recordRetainedUserHome(deps.store, ownerUid, home);
    }
    if (retainedHome) {
      if (home.id !== retainedHome.id || home.source !== retainedHome.source) throw new Error(`User ${ownerUid}: VM attached another home`);
      await recordVmObservation(deps, gatewayId, { vmHome: { restoreCheckpoint: CLEAR } }, "retained home disk");
    }
    return home;
 }

async function deleteOwnedRebuildVms(
  deps: VmLifecycleDeps, ownerUid: string, candidates: readonly GatewayVmDescription[],
  recordedDisks: readonly RetainedUserHome[], active: RetainedUserHome | null,
): Promise<boolean> {
  const disks = new Map<string, RetainedUserHome>();
  for (const home of [...recordedDisks, ...(active ? [active] : [])]) disks.set(home.id, home);
  const original = await deps.vm.findByLabels(ownerVmLabels(deps.environment, ownerUid));
  const computers = original ? [...candidates, original] : candidates;
  for (const vm of computers) {
    const home = await deps.vm.retainHome(vm.name, vm.zone, ownerUid);
    if (!disks.has(home.id)) {
      await deps.store.transaction({ label: "durable-rebuild.inventory-owned-vm-home" }, async tx => {
        const runtime = vm.gatewayId ? await tx.fleetRegistry.get(vm.gatewayId) : null;
        const candidate = readDurableRebuildCandidateHome(runtime);
        if (!runtime || !candidate || candidate.uid !== ownerUid || runtime.vm?.instanceId !== vm.instanceId ||
            (candidate.instanceId && candidate.instanceId !== vm.instanceId) ||
            (candidate.home ? candidate.home.id !== home.id : home.name !== `${vm.name}-home`)) {
          throw new Error("Unjournaled rebuild VM home must be inventoried before owner erasure");
        }
        await tx.fleetRegistry.patch(runtime.gatewayId, { vmHome: {
          ...runtime.vmHome, durableRebuildCandidate: { ...candidate, instanceId: vm.instanceId, home },
        } }, { revision: runtime.revision });
      });
      disks.set(home.id, home);
    }
    await deps.vm.delete(vm.name, vm.zone);
  }
  for (const home of disks.values()) await deps.vm.deleteRetainedHome(home, ownerUid);
  await deps.store.users.records.patch(ownerUid, { home: { homeDisk: CLEAR } });
  return true;
}

function assertRebuildCandidateInventory(deps: VmLifecycleDeps, ownerUid: string, vm: GatewayVmDescription,
  gatewayId: string, instanceId?: string): void {
  const labels = rebuildVmLabels(deps.environment, ownerUid);
  if (vm.gatewayId !== gatewayId || (instanceId && vm.instanceId !== instanceId) ||
      Object.entries(labels).some(([key, value]) => vm.labels[key] !== value)) {
    throw new Error("Durable rebuild candidate changed before erasure");
  }
}

async function readOwnedRebuildInventory(deps: VmLifecycleDeps, ownerUid: string): Promise<{
  candidates: GatewayVmDescription[]; disks: RetainedUserHome[]; retiredGateways: string[]; tracked: boolean;
}> {
  const candidates: GatewayVmDescription[] = [];
  const disks: RetainedUserHome[] = [];
  const retiredGateways = new Set<string>();
  let tracked = false;
  for (const runtime of await deps.store.fleetRegistry.list({ runtime: "gce-vm" })) {
    const candidate = readDurableRebuildCandidateHome(runtime);
    if (candidate?.uid === ownerUid) {
      tracked = true;
      if (runtime.retiredAt) retiredGateways.add(runtime.gatewayId);
      if (candidate.home) disks.push(candidate.home);
      const vm = await deps.vm.find(rebuildVmName(deps.environment, ownerUid, runtime.gatewayId));
      if (vm) {
        assertRebuildCandidateInventory(deps, ownerUid, vm, runtime.gatewayId, candidate.instanceId);
        candidates.push(vm);
      }
    }
    const retired = runtime.vmHome?.durableRebuildRetiredHome as { uid?: unknown } | undefined;
    if (retired?.uid !== ownerUid) continue;
    const retiredHome = readDurableRebuildRetiredHome(runtime);
    if (retiredHome) {
      if (!runtime.retiredAt) throw new Error("Rebuild source retirement has not finished");
      disks.push(retiredHome);
      retiredGateways.add(runtime.gatewayId);
    }
  }
  return { candidates, disks, retiredGateways: [...retiredGateways], tracked };
}

async function deleteOwnedVm(deps: VmLifecycleDeps, ownerUid: string): Promise<boolean> {
    let home = await readRetainedUserHome(deps.store, ownerUid);
    const rebuild = await readOwnedRebuildInventory(deps, ownerUid);
    if (rebuild.tracked || rebuild.disks.length) {
      const deleted = await deleteOwnedRebuildVms(deps, ownerUid, rebuild.candidates, rebuild.disks, home);
      for (const gatewayId of rebuild.retiredGateways) await deps.store.fleetRegistry.delete(gatewayId);
      return deleted;
    }
    const description = await deps.vm.findByLabels(ownerVmLabels(deps.environment, ownerUid));
    if (!description) {
      if (home) {
        await deps.vm.deleteRetainedHome(home, ownerUid);
        await deps.store.users.records.patch(ownerUid, { home: { homeDisk: CLEAR } });
        return true;
      }
      deps.log(`[vm-gateway-runtime] ${ownerUid} has no VM to delete`);
      return false;
    }
    home ??= await deps.vm.retainHome(description.name, description.zone, ownerUid);
    await recordRetainedUserHome(deps.store, ownerUid, home);
    await deps.vm.delete(description.name, description.zone);
    await deps.vm.deleteRetainedHome(home, ownerUid);
    await deps.store.users.records.patch(ownerUid, { home: { homeDisk: CLEAR } });
    deps.log(`[vm-gateway-runtime] deleted VM ${description.name} in ${description.zone} (was ${description.status}, bound to ${description.gatewayId ?? "no gateway"})`);
    return true;
  }


function assertReplacementOwner(deps: VmLifecycleDeps, data: VmRuntimeFields | undefined, description: GatewayVmDescription): string {
  const ownerUid = parkedVmOwner(data, description);
  if (!ownerUid || description.metadata["octogee-owner-uid"] !== ownerUid
    || Object.entries(ownerVmLabels(deps.environment, ownerUid)).some(([key, value]) => description.labels[key] !== value)) throw new Error("boot replacement VM owner/environment/purpose differs");
  return ownerUid;
}

async function assertHomeAssignment(store: PlatformStateStore, ownerUid: string, gatewayId: string, boot = false): Promise<void> {
  const assigned = (await store.users.records.get(ownerUid))?.gateway?.gatewayId;
  if (assigned && assigned !== gatewayId) {
    const root = boot ? await store.gateways.roots.get(assigned) : null;
    if (root?.gatewayClass !== "shared") throw new Error("boot replacement home is assigned to another gateway");
  }
}

const REPLACEMENT_RECOVERY_MIN_FREE_BYTES = 2 * 1024 ** 3;
export const RECOVERY_REPORT_MAX_AGE_AT_PARK_MS = 10 * 60_000;

export function assertReplacementRecoveryCapacity(data: VmRuntimeFields | undefined, vm: GatewayVmState, description: GatewayVmDescription): void {
  const refuse = (reason: string): never => { throw new Error(`boot replacement ${reason}; source boot/home kept`); };
  const recovery = data?.vmBootRecovery as { instanceId?: string; observedAt?: number } | undefined;
  if (!isGatewayVmBootRecoverySample(recovery)) return refuse("has no native recovery report from this VM yet");
  if (!recovery.ready) return refuse(`recovery reports not ready for bundle ${recovery.bundleVersion}`);
  if (recovery.retainedPoints > 1) return refuse(`requires at most 1 retained point, found ${recovery.retainedPoints} retained recovery points`);
  if (recovery.freeBytes < REPLACEMENT_RECOVERY_MIN_FREE_BYTES) return refuse(`recovery point needs ${REPLACEMENT_RECOVERY_MIN_FREE_BYTES} bytes free, found ${recovery.freeBytes} bytes`);
  const identity = recovery as typeof recovery & { instanceId?: string; observedAt?: number };
  if (identity.instanceId !== description.instanceId) return refuse(`recovery receipt from instance ${identity.instanceId ?? "unknown"} but this VM is ${description.instanceId}`);
  if (typeof identity.observedAt !== "number" || identity.observedAt < vm.updatedAt - RECOVERY_REPORT_MAX_AGE_AT_PARK_MS) return refuse(`recovery receipt observed at ${identity.observedAt ?? "unknown"} is older than VM state at ${vm.updatedAt}`);
  if (description.lastStartedAt !== null && identity.observedAt < description.lastStartedAt) return refuse(`recovery receipt observed at ${identity.observedAt} predates the VM's last start at ${description.lastStartedAt}`);
  if ((recovery.retainedPoints === 0) !== (recovery.currentPointId === null)) return refuse(`recovery point count ${recovery.retainedPoints} disagrees with current point ${recovery.currentPointId ?? "none"}`);
}

function assertReplacementRoot(root: GatewayRoot | null, desired: string | null, forceOwnerUid?: string): void {
  if (desired === null && root) throw new Error("force replacement requires a valid retired gateway or an absent gateway root");
  if (!forceOwnerUid) return;
  if (!root && desired !== null) throw new Error("force replacement gateway disappeared");
  if (root && (root.ownerUid !== forceOwnerUid || root.gatewayClass !== "isolated" || root.desiredStatus !== desired)) throw new Error("force replacement gateway owner changed or status changed");
}

async function replacementRecord(deps: VmLifecycleDeps, gatewayId: string, desired: string | null, forceOwnerUid?: string): Promise<VmRecord> {
  const record = await readVmRecord(deps.store, gatewayId);
  const forceRoot = forceOwnerUid ? { root: await deps.store.gateways.roots.get(gatewayId) } : null;
  if (forceRoot) assertReplacementRoot(forceRoot.root, desired, forceOwnerUid);
  if (record.data !== undefined) return record;
  if (desired !== "retired" && !(forceOwnerUid && desired === null)) return record;
  const root = forceRoot ? forceRoot.root : await deps.store.gateways.roots.get(gatewayId);
  assertReplacementRoot(root, desired, forceOwnerUid);
  const ownerUid = forceOwnerUid ?? nonEmptyString(root?.ownerUid);
  const parked = ownerUid ? await readParkedVm(deps.store, ownerUid) : null;
  if (!parked || parked.gatewayId !== gatewayId) throw new Error("retired replacement requires the same owner-anchored parked VM");
  return { data: { runtime: "gce-vm", vmInstance: { ownerUid }, vmSpec: parked.vmSpec, ...(parked.bootRecovery ? { vmBootRecovery: { ...parked.bootRecovery } } : {}) },
    vm: { instanceName: parked.instanceName, zone: parked.zone, instanceId: parked.instanceId, updatedAt: parked.parkedAt,
      internalIp: null, status: "TERMINATED", startedAt: null, provisioningModel: null, stopReason: "idle" } };
}

async function clearForceReplacementRuntime(deps: VmLifecycleDeps, gatewayId: string, ownerUid: string, instanceId: string): Promise<boolean> {
  return deps.store.transaction({ label: "vm-computer.clear-force-replacement" }, async (tx) => {
    const [runtime, root] = await Promise.all([tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId)]);
    if (root && (root.ownerUid !== ownerUid || root.gatewayClass !== "isolated" || !["paused", "retired"].includes(root.desiredStatus))) throw new Error("replacement gateway identity changed");
    if (!runtime) return false;
    const runtimeOwner = runtime.vmInstance?.ownerUid;
    if ((runtime.vm != null && runtime.vm.instanceId !== instanceId) || (runtimeOwner != null && runtimeOwner !== ownerUid)) throw new Error("replacement runtime identity changed");
    await tx.fleetRegistry.patch(
      gatewayId,
      { vm: null, vmInstance: CLEAR, vmHome: observedVmHome(runtime.vmHome, CLEARED_HOME_REQUESTS) },
      { revision: runtime.revision },
    );
    return true;
  });
}

async function finishForceRuntimeClear(deps: VmLifecycleDeps, gatewayId: string, ownerUid: string, instanceId?: string): Promise<void> {
  if (!instanceId) throw new Error("force replacement requires the recorded VM identity");
  if (await clearForceReplacementRuntime(deps, gatewayId, ownerUid, instanceId)) return;
  if (await deps.readDesiredStatus(gatewayId) === null &&
    (await deps.store.gateways.roots.get(gatewayId)) === null &&
    (await readParkedVm(deps.store, ownerUid))?.gatewayId === gatewayId &&
    (await readVmRecord(deps.store, gatewayId)).data === undefined) return;
  if (await deps.readDesiredStatus(gatewayId) === "retired" && (await readVmRecord(deps.store, gatewayId)).data === undefined) return;
  throw new Error("replacement runtime record disappeared; retained home preserved");
}

async function clearReplacementRuntime(deps: VmLifecycleDeps, gatewayId: string, boot = false, forceOwnerUid?: string, expectedInstanceId?: string): Promise<void> {
  if (forceOwnerUid) return finishForceRuntimeClear(deps, gatewayId, forceOwnerUid, expectedInstanceId);
  const cleared = boot
    ? await recordVmObservation(deps, gatewayId, { vm: null, vmHome: CLEARED_HOME_REQUESTS }, "replacement")
    : await clearReplacedVm(deps, gatewayId);
  if (cleared) return;
  if (await deps.readDesiredStatus(gatewayId) !== "retired" || (await readVmRecord(deps.store, gatewayId)).data !== undefined) {
    throw new Error("replacement runtime record disappeared; retained home preserved");
  }
}

function bootHoldsProjectWork(user: PlatformUserRecord | null): boolean {
  return user?.home.projectStorageNativeBoot === true;
}

async function assertNoBootProjectStorage(store: PlatformStateStore, ownerUid: string): Promise<void> {
  if (bootHoldsProjectWork(await store.users.records.get(ownerUid))) throw new Error("boot replacement cannot discard unpublished project work; source boot and home retained");
}

function replacementStatusAllowed(desired: string | null, boot: boolean): desired is string {
  return desired === "paused" || desired === "retired" || (boot && desired === "running");
}

function assertReplacementObservation(observed: GatewayVmDescription | null, vm: GatewayVmState, gatewayId: string): asserts observed is GatewayVmDescription {
  if (!observed || observed.instanceId !== vm.instanceId || observed.gatewayId !== gatewayId || !PARKED_STATUSES.has(observed.status)) throw new Error("boot replacement requires the same verified stopped VM");
}

async function replacementObservation(deps: VmLifecycleDeps, gatewayId: string, boot: boolean, forceOwnerUid?: string, expectedInstanceId?: string) {
  const desired = await deps.readDesiredStatus(gatewayId);
  if (!replacementStatusAllowed(desired, boot) && !(forceOwnerUid && desired === null)) throw new Error("boot replacement requires a paused or retired gateway, or a stopped VM during boot");
  const { data, vm } = await replacementRecord(deps, gatewayId, desired, forceOwnerUid);
  if (!vm || !vm.instanceId || resolveGatewayRuntime(data?.runtime) !== "gce-vm") throw new Error("boot replacement requires a recorded GCE VM");
  if (forceOwnerUid && (!expectedInstanceId || vm.instanceId !== expectedInstanceId)) throw new Error("force replacement VM changed");
  const observed = await deps.vm.describe(vm.instanceName, vm.zone);
  assertReplacementObservation(observed, vm, gatewayId);
  if (forceOwnerUid && assertReplacementOwner(deps, data, observed) !== forceOwnerUid) throw new Error("force replacement owner changed");
  return { data, vm, observed };
}

async function prewarmReplacementRecovery(
  deps: VmLifecycleDeps,
  data: VmRuntimeFields | undefined,
  ownerUid: string,
  gatewayId: string,
  instanceId: string,
): Promise<VmRuntimeFields | undefined> {
  const operation = await readActiveParkedPrewarm(deps.store, ownerUid);
  const output = operation?.output;
  if (operation?.gatewayId !== gatewayId || output?.prewarmState !== "booting" ||
      output.previousInstanceId !== instanceId || !isGatewayVmBootRecoverySample(output.repairedBootRecovery)) return data;
  return { ...data, vmBootRecovery: { ...output.repairedBootRecovery } };
}

async function replacementSource(deps: VmLifecycleDeps, gatewayId: string, options: ReplacementOptions): Promise<{ description: GatewayVmDescription; ownerUid: string; spec: GatewayVmSpec }> {
  const { boot = false, forceOwnerUid, expectedInstanceId, preserveSuspension } = options;
  const { data, vm, observed } = await replacementObservation(deps, gatewayId, boot, forceOwnerUid, expectedInstanceId);
  const ownerUid = assertReplacementOwner(deps, data, observed);
  if (forceOwnerUid && forceOwnerUid !== ownerUid) throw new Error("force replacement owner changed");
  if (!boot && !forceOwnerUid) await assertNoBootProjectStorage(deps.store, ownerUid);
  const recovery = boot && !forceOwnerUid ? await prewarmReplacementRecovery(deps, data, ownerUid, gatewayId, vm.instanceId!) : data;
  if (!forceOwnerUid) assertReplacementRecoveryCapacity(recovery, vm, observed);
  await assertVmUnbound(deps, gatewayId, observed);
  await assertHomeAssignment(deps.store, ownerUid, gatewayId, boot || !!forceOwnerUid);
  const spec = recordedSpecInConfiguredZones(data?.vmSpec, deps.vmSpec);
  const description = preserveSuspension ? observed : await stopSuspendedVm(deps, gatewayId, observed, "replace its boot");
  if (!forceOwnerUid && description !== observed) assertReplacementRecoveryCapacity(recovery, vm, description);
  return { description, ownerUid, spec };
}

function assertAbsentReplacementRecord(input: { gatewayId: string; source: NonNullable<RetainedBootImage["sourceComputer"]>; home: RetainedUserHome; record: VmRecord; desired: string }): void {
  const { gatewayId, source, home } = input;
  const { vm } = input.record;
  if (input.record.data === undefined && input.desired !== "retired") throw new Error("replacement retry runtime record disappeared; retained home preserved");
  if (input.record.data !== undefined && resolveGatewayRuntime(input.record.data.runtime) !== "gce-vm") throw new Error("replacement retry requires the original GCE substrate");
  if (source.gatewayId !== gatewayId || source.zone !== home.zone || !source.name || !source.instanceId) throw new Error("replacement source anchor is malformed");
  if (vm && (vm.instanceId !== source.instanceId || vm.instanceName !== source.name || vm.zone !== source.zone)) throw new Error("replacement retry runtime belongs to another VM");
}

async function releaseReplacementOwner(deps: VmLifecycleDeps, input: { ownerUid: string; gatewayId: string; instanceId: string; operationId: string; force: boolean }): Promise<void> {
  const { ownerUid, gatewayId, instanceId, operationId, force } = input;
  if (force) return finishVmRecovery(deps.store, { ownerUid, gatewayId, instanceId, operationId });
  const parked = await readParkedVm(deps.store, ownerUid);
  if (parked?.instanceId === instanceId && parked.gatewayId === gatewayId) await releaseParkedVm(deps.store, ownerUid);
}

async function assertAbsentReplacementStatus(deps: VmLifecycleDeps, gatewayId: string, desired: string | null, boot: boolean, forceOwnerUid?: string): Promise<void> {
  if (replacementStatusAllowed(desired, boot)) return;
  if (forceOwnerUid && desired === null && (await deps.store.gateways.roots.get(gatewayId)) === null) return;
  throw new Error("boot replacement retry requires paused or retired status, or an active boot");
}

async function finishAbsentBootReplacement(deps: VmLifecycleDeps, gatewayId: string, operationId: string, options: ReplacementOptions): Promise<Record<string, unknown> | null> {
  const { boot = false, forceOwnerUid, expectedInstanceId } = options;
  const ownerUid = forceOwnerUid ?? nonEmptyString((await deps.store.gateways.roots.get(gatewayId))?.ownerUid);
  if (!ownerUid) return null;
  const home = await readRetainedUserHome(deps.store, ownerUid);
  const pin = (home as (RetainedUserHome & { bootImage?: RetainedBootImage }) | null)?.bootImage;
  if (!home || pin?.operationId !== operationId || !pin.sourceComputer) return null;
  const source = pin.sourceComputer;
  if (forceOwnerUid && source.instanceId !== expectedInstanceId) throw new Error("force replacement VM changed");
  if (await deps.vm.describe(source.name, source.zone)) return null;
  const desired = await deps.readDesiredStatus(gatewayId);
  await assertAbsentReplacementStatus(deps, gatewayId, desired, boot, forceOwnerUid);
  const record = await readVmRecord(deps.store, gatewayId);
  assertAbsentReplacementRecord({ gatewayId, source, home, record, desired: desired ?? "retired" });
  await assertHomeAssignment(deps.store, ownerUid, gatewayId, boot || !!forceOwnerUid);
  await deps.vm.verifyDetachedHome(home, ownerUid);
  const image = await selectRetainedBootImage({ store: deps.store, vm: deps.vm, ownerUid, home, spec: deps.vmSpec });
  await clearReplacementRuntime(deps, gatewayId, boot, forceOwnerUid, expectedInstanceId);
  await releaseReplacementOwner(deps, { ownerUid, gatewayId, instanceId: source.instanceId, operationId, force: !!forceOwnerUid });
  return { instanceName: source.name, home, previous: pin.previous, image, bootDeleted: true, resumeRequired: true };
}

async function logPossibleUnsavedProjects(deps: VmLifecycleDeps, gatewayId: string, ownerUid: string, boot: boolean): Promise<void> {
  if (boot && bootHoldsProjectWork(await deps.store.users.records.get(ownerUid))) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: project autosave is best-effort; unsaved project work on the old boot disk may be lost`);
  }
}

async function confirmForceReplacement(deps: VmLifecycleDeps, input: { fence: { ownerUid: string; gatewayId: string; instanceId: string; operationId: string } | null; boot: boolean; source: GatewayVmDescription; assertAuthority: () => Promise<void> }): Promise<void> {
  if (!input.fence) return;
  await input.assertAuthority();
  await assertVmRecoveryFence(deps.store, input.fence);
  const finalSource = await replacementSource(deps, input.fence.gatewayId, { boot: input.boot, forceOwnerUid: input.fence.ownerUid, expectedInstanceId: input.fence.instanceId });
  verifiedStoppedVm(input.source, finalSource.description);
}

async function replaceStoppedVm(deps: VmLifecycleDeps, gatewayId: string, operationId: string, assertAuthority: () => Promise<void>, options: ReplacementOptions = {}): Promise<Record<string, unknown>> {
  const { boot = false, expectedImageId, forceOwnerUid, expectedInstanceId } = options;
  if (forceOwnerUid && !expectedInstanceId) throw new Error("force replacement requires the recorded VM identity");
  await assertAuthority();
  const fence = forceOwnerUid && expectedInstanceId ? { ownerUid: forceOwnerUid, gatewayId, instanceId: expectedInstanceId, operationId } : null;
  if (fence) await assertVmRecoveryFence(deps.store, fence);
  const completed = await finishAbsentBootReplacement(deps, gatewayId, operationId, options);
  if (completed) return completed;
  const source = await replacementSource(deps, gatewayId, options);
  await logPossibleUnsavedProjects(deps, gatewayId, source.ownerUid, boot);
  const home = await deps.vm.retainHome(source.description.name, source.description.zone, source.ownerUid);
  await recordRetainedUserHome(deps.store, source.ownerUid, home);
  const previous = await deps.vm.readBootImage(source.description.name, source.description.zone);
  const selected = await selectRetainedBootImage({ store: deps.store, vm: deps.vm, ownerUid: source.ownerUid, home, spec: source.spec, previous, operationId, sourceComputer: { name: source.description.name, zone: source.description.zone, instanceId: source.description.instanceId!, gatewayId } });
  if (expectedImageId && selected.id !== expectedImageId) throw new Error("VM image family changed during boot upgrade; retry on a later boot");
  await assertAuthority();
  if (fence) await assertVmRecoveryFence(deps.store, fence);
  const confirmed = await replacementSource(deps, gatewayId, { ...options, preserveSuspension: false });
  verifiedStoppedVm(source.description, confirmed.description);
  const retained = await deps.vm.retainHome(confirmed.description.name, confirmed.description.zone, source.ownerUid);
  if (retained.id !== home.id || retained.source !== home.source) throw new Error("boot replacement home changed before deletion");
  await recordRetainedUserHome(deps.store, source.ownerUid, retained);
  await confirmForceReplacement(deps, { fence, boot, source: source.description, assertAuthority });
  await deps.vm.deleteRetainingHome(source.description.name, source.description.zone, source.ownerUid, home, source.description.instanceId!);
  await clearReplacementRuntime(deps, gatewayId, boot, forceOwnerUid, expectedInstanceId);
  await releaseReplacementOwner(deps, { ownerUid: source.ownerUid, gatewayId, instanceId: source.description.instanceId!, operationId, force: !!fence });
  deps.log(`[vm-gateway-runtime] ${gatewayId}: replaced platform boot; retained home ${home.name}/${home.id}; resume uses ${selected.name}/${selected.id}`);
  return { instanceName: source.description.name, home, previous, image: selected, bootDeleted: true, resumeRequired: true, ...(forceOwnerUid ? { force: true } : {}) };
}


  function capacityDiffers(description: GatewayVmDescription, spec: GatewayVmSpec): boolean {
    return description.machineType !== spec.machineType || description.provisioningModel !== spec.provisioningModel;
  }

  async function reconcileVmCapacity(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription, spec: GatewayVmSpec): Promise<GatewayVmDescription> {
    if (!capacityDiffers(description, spec)) return description;
    if (!PARKED_STATUSES.has(description.status)) throw new Error(`VM ${description.name}: expected ${spec.machineType} ${spec.provisioningModel}, observed ${description.machineType} ${description.provisioningModel}; pause and resume to apply the tier capacity`);
    description = await stopSuspendedVm(deps, gatewayId, description, description.machineType !== spec.machineType ? "change its machine type" : "change its provisioning model");
    if (description.machineType !== spec.machineType) await deps.vm.setMachineType(description.name, description.zone, spec.machineType);
    if (description.provisioningModel !== spec.provisioningModel) await deps.vm.setProvisioningModel(description.name, description.zone, spec.provisioningModel);
    const resized = await deps.vm.describe(description.name, description.zone);
    if (!resized || resized.machineType !== spec.machineType) throw new Error(`VM ${description.name}: machine type did not converge to ${spec.machineType}`);
    if (resized.provisioningModel !== spec.provisioningModel) throw new Error(`VM ${description.name}: provisioning model did not converge to ${spec.provisioningModel}`);
    await recordVmObservation(deps, gatewayId, { vm: stateFrom(resized, deps.now(), null) }, "resize");
    return resized;
  }

  async function recordHomeCapacity(store: PlatformStateStore, ownerUid: string, capacity: Record<string, unknown>): Promise<void> {
    await store.transaction({ label: "vm-computer.record-home-capacity" }, async (tx) => {
      const user = await tx.users.records.get(ownerUid);
      if (!user) throw new MissingRecordError({ aggregate: "builder", key: ownerUid });
      await tx.users.records.patch(ownerUid, { home: { homeCapacity: { ...user.home.homeCapacity, ...capacity } } }, { revision: user.revision });
    });
  }

  async function reconcileHomeCapacity(deps: VmLifecycleDeps, input: { gatewayId: string; ownerUid: string; description: GatewayVmDescription; home: RetainedUserHome; spec: GatewayVmSpec }): Promise<GatewayVmDescription> {
    const { gatewayId, ownerUid, spec } = input;
    let { home, description } = input;
    const applyOnResume = (home.sizeGb < spec.homeDiskSizeGb || capacityDiffers(description, spec)) && !PARKED_STATUSES.has(description.status);
    if (applyOnResume) deps.log(`[vm-gateway-runtime] ${gatewayId}: tier capacity will apply on the next resume; preserving running VM ${description.name}`);
    if (!applyOnResume && home.sizeGb < spec.homeDiskSizeGb) {
      description = await stopSuspendedVm(deps, gatewayId, description, "grow its home");
      home = await deps.vm.expandHome(home, ownerUid, spec.homeDiskSizeGb);
      await recordRetainedUserHome(deps.store, ownerUid, home);
    }
    let status = "ready";
    if (home.sizeGb < spec.homeDiskSizeGb) status = "grow-pending";
    if (home.sizeGb > spec.homeDiskSizeGb) status = "shrink-pending";
    await recordHomeCapacity(deps.store, ownerUid, { desiredGiB: spec.homeDiskSizeGb, allocatedGiB: home.sizeGb, status, diskId: home.id, applyOnResume });
    return applyOnResume ? description : reconcileVmCapacity(deps, gatewayId, description, spec);
  }

async function resumeVm(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription): Promise<GatewayVmDescription> {
  const resumed = await deps.vm.resume(description.name, description.zone);
  const after = (await deps.vm.describe(description.name, description.zone)) ?? description;
  deps.log(`[vm-gateway-runtime] ${gatewayId}: resumed ${description.name} -> ${after.status}${resumed.fellBackToStandard ? " (on-demand fallback)" : ""}`);
  return after;
}

function canRetrySpot(description: GatewayVmDescription, preferred: GatewayVmSpec["provisioningModel"]): boolean {
  return preferred === "SPOT" && description.provisioningModel === "STANDARD" && STOPPED_STATUSES.has(description.status);
}

async function retrySpot(deps: VmLifecycleDeps, description: GatewayVmDescription): Promise<GatewayVmDescription> {
  await deps.vm.setProvisioningModel(description.name, description.zone, "SPOT");
  const updated = verifiedStoppedVm(description, await deps.vm.describe(description.name, description.zone));
  if (updated.provisioningModel !== "SPOT") throw new Error(`VM ${description.name}: provisioning model did not converge to SPOT`);
  return updated;
}

async function bindParkedVm(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription, input: CreateGatewayVmInput): Promise<GatewayVmDescription> {
  if (description.metadata["gateway-image"] !== input.metadata["gateway-image"]) {
    description = await stopSuspendedVm(deps, gatewayId, description, "change its Gateway image");
  }
  try {
    await deps.vm.bind(description.name, description.zone, bindingOf(input));
    return description;
  } catch (err) {
    if (description.status !== "SUSPENDED") throw err;
    deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: could not bind suspended ${description.name} (${errorMessage(err)}); stopping it to refresh its bootstrap metadata`);
  }
  const stopped = await stopSuspendedVm(deps, gatewayId, description, "refresh its bootstrap metadata");
  await deps.vm.bind(stopped.name, stopped.zone, bindingOf(input));
  return stopped;
}

type ActiveParkedPrewarm = NonNullable<Awaited<ReturnType<typeof readActiveParkedPrewarm>>>;

function explicitPrewarmBootImage(prewarm: ActiveParkedPrewarm): string {
  const request = parkedPrewarmInput(prewarm);
  if (request.mode === GUEST_RELEASE_MODE) throw new Error("Guest releases cannot replace the boot image");
  return request.bootImageId;
}

async function upgradeStoppedBoot(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription, spec: GatewayVmSpec, prewarm: ActiveParkedPrewarm): Promise<GatewayVmDescription | null> {
  const instanceId = description.instanceId;
  if (!instanceId || !PARKED_STATUSES.has(description.status)) return description;
  const requested = explicitPrewarmBootImage(prewarm);
  try {
    const [current, latest] = await Promise.all([
      deps.vm.readBootImage(description.name, description.zone),
      deps.vm.readFamilyImage(spec.imageFamily, spec.imageProject),
    ]);
    if (latest.id !== requested) throw new Error("Parked computer prewarm boot image changed");
    if (current.id === latest.id) return description;
    const ownerUid = nonEmptyString(description.metadata["octogee-owner-uid"]);
    if (!ownerUid) throw new Error("VM boot upgrade requires the recorded owner");
    const operationId = `boot-${gatewayId}-${instanceId}-${latest.id}`;
    await deps.journalBootUpgrade({ gatewayId, ownerUid, instanceId, imageId: latest.id }, async (assertAuthority) => {
      await replaceStoppedVm(deps, gatewayId, operationId, assertAuthority, { boot: true, expectedImageId: latest.id, preserveSuspension: true });
    });
    return null;
  } catch (error) {
    if (error instanceof RetainedBootSchedulerLineageError) await finishParkedGatewayPrewarm(deps.store, prewarm, deps.now(), "rollback", {
      instanceId, bootImageId: requested, reason: error.message,
    });
    throw error;
  }
}

async function confirmRetainedHome(deps: VmLifecycleDeps, gatewayId: string, description: GatewayVmDescription, recovery: GatewayVmHomeCheckpoint | null): Promise<void> {
  if (!recovery || description.instanceId !== recovery.instanceId) return;
  const retained = await recordVmObservation(deps, gatewayId, { vmHome: { restoreCheckpoint: CLEAR } }, "retained home");
  if (!retained) throw new Error(`gateway ${gatewayId}: cannot confirm the retained home`);
}

async function adoptParkedBootRecovery(deps: VmLifecycleDeps, gatewayId: string, ownerUid: string,
  description: GatewayVmDescription, bind: (description: GatewayVmDescription) => Promise<GatewayVmDescription>
): Promise<GatewayVmDescription> {
  const parked = await readParkedVm(deps.store, ownerUid);
  if (!parked?.bootRecovery || parked.gatewayId !== description.gatewayId || parked.instanceId !== description.instanceId
    || parked.instanceName !== description.name || parked.zone !== description.zone) return description;
  await assertVmUnbound(deps, gatewayId, description);
  const recorded = await recordVmObservation(deps, gatewayId, {
    vm: stateFrom(description, parked.parkedAt, "idle"), vmBootRecovery: { ...parked.bootRecovery },
  }, "parked VM adoption");
  return recorded ? bind(description) : description;
}

async function prepareParkedUpgrade(deps: VmLifecycleDeps, input: {
  gatewayId: string; ownerUid: string; description: GatewayVmDescription; spec: GatewayVmSpec;
  bind: (description: GatewayVmDescription) => Promise<GatewayVmDescription>;
  prewarm?: ActiveParkedPrewarm;
}): Promise<GatewayVmDescription | null> {
  const { gatewayId, ownerUid, spec } = input;
  let { description } = input;
  if (!PARKED_STATUSES.has(description.status)) return description;
  if (description.gatewayId !== gatewayId) {
    description = await adoptParkedBootRecovery(deps, gatewayId, ownerUid, description, input.bind);
  }
  if (!input.prewarm) return description;
  if (description.metadata["octogee-owner-uid"] === ownerUid) {
    return upgradeStoppedBoot(deps, gatewayId, description, spec, input.prewarm);
  }
  deps.log(`[vm-gateway-runtime] ${gatewayId}: boot image upgrade skipped; VM owner binding requires reconciliation`);
  return description;
}

function replacementPinMatches(gatewayId: string, vm: GatewayVmState | null, pin: RetainedBootImage | undefined): boolean {
  const source = pin?.sourceComputer;
  if (!pin?.operationId?.startsWith(`boot-${gatewayId}-`) || source?.gatewayId !== gatewayId) return false;
  return !vm || (vm.instanceId === source.instanceId && vm.instanceName === source.name && vm.zone === source.zone);
}

async function ensureReplacementOrPending(
  deps: VmLifecycleDeps,
  ensureVm: VmLifecycle["ensureVm"],
  gatewayId: string,
  image: string,
  owner: string,
): Promise<void> {
  try {
    await ensureVm(gatewayId, image, owner, await deps.resolveBridge());
  } catch (error) {
    if (error instanceof VmCreationPendingError) return;
    throw error;
  }
  await deps.reconcileRoutes();
}

async function recoverMissingReplacement(deps: VmLifecycleDeps, input: {
  gatewayId: string; data: VmRuntimeFields | undefined; vm: GatewayVmState | null;
  ensureVm: VmLifecycle["ensureVm"];
}): Promise<void> {
  const { gatewayId, data, vm } = input;
  const instance = data?.vmInstance as { ownerUid?: unknown; image?: { repository?: unknown; tag?: unknown } } | undefined;
  const owner = nonEmptyString(instance?.ownerUid);
  const repository = nonEmptyString(instance?.image?.repository);
  const tag = nonEmptyString(instance?.image?.tag);
  const home = owner ? await readRetainedUserHome(deps.store, owner) : null;
  const pin = (home as (RetainedUserHome & { bootImage?: RetainedBootImage }) | null)?.bootImage;
  if (owner && repository && tag && replacementPinMatches(gatewayId, vm, pin)) {
    await ensureReplacementOrPending(deps, input.ensureVm, gatewayId, `${repository}:${tag}`, owner);
    return;
  }
  deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: ${vm?.instanceName ?? "computer"} is absent from Compute while the gateway expects it`);
}

function vmCreations(deps: VmLifecycleDeps) {
  const creations = new Map<string, VmCreation>();
  const deletingOwners = new Set<string>();
  const ofOwner = (ownerUid: string) => [...creations.values()].filter((creation) => creation.ownerUid === ownerUid);

  async function insert(gatewayId: string, input: CreateGatewayVmInput): Promise<void> {
    const zones = input.zones.length <= 1 ? input.zones : spreadZones(input.zones, await occupiedVmZones(deps.vm, deps.environment));
    const created = await deps.vm.create({ ...input, zones });
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${created.alreadyExisted ? "adopted" : "created"} ${input.instanceName} in ${created.description.zone} (${created.provisioningModel})`);
    if (!(await recordVmObservation(deps, gatewayId, { vm: stateFrom(created.description, deps.now(), null) }, "creation"))) {
      await deps.vm.stop(created.description.name, created.description.zone);
      deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: created ${input.instanceName} in ${created.description.zone} after its runtime record was deleted; stopped it for the owner's next user or erasure`);
    }
  }

  function assertNoneInFlight(gatewayId: string, ownerUid: string): void {
    if (deletingOwners.has(ownerUid)) throw new Error(`the VM of ${ownerUid} is being deleted; not creating one until the deletion finishes`);
    const creation = creations.get(gatewayId);
    if (creation) {
      if (creation.failure !== undefined) {
        throw new Error(`creating ${creation.instanceName} failed: ${errorMessage(creation.failure)}; retrying after ${VM_CREATION_RETRY_MS}ms`);
      }
      throw new VmCreationPendingError(`VM ${creation.instanceName} is being created; converging it once Compute finishes`);
    }
    const ownerCreation = ofOwner(ownerUid)[0];
    if (ownerCreation) throw new Error(`VM ${ownerCreation.instanceName} is being created for ${ownerCreation.gatewayId}; retrying once it exists`);
  }

  return {
    isDeleting: (ownerUid: string) => deletingOwners.has(ownerUid),
    has: (gatewayId: string) => creations.has(gatewayId),
    inserted: (gatewayId: string) => creations.get(gatewayId)?.inserted,
    assertNoneInFlight,

    async deleting<T>(ownerUid: string, deletion: () => Promise<T>): Promise<T> {
      deletingOwners.add(ownerUid);
      try {
        await Promise.all(ofOwner(ownerUid).map((creation) => creation.inserted));
        return await deletion();
      } finally {
        deletingOwners.delete(ownerUid);
      }
    },

    begin(gatewayId: string, ownerUid: string, input: CreateGatewayVmInput): VmCreationPendingError {
      assertNoneInFlight(gatewayId, ownerUid);
      const creation: VmCreation = { gatewayId, ownerUid, instanceName: input.instanceName, inserted: Promise.resolve() };
      creation.inserted = insert(gatewayId, input).catch((err: unknown) => {
        creation.failure = err;
        deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: creating ${input.instanceName} failed: ${errorMessage(err)}; retrying after ${VM_CREATION_RETRY_MS}ms`);
      });
      creations.set(gatewayId, creation);
      deps.log(`[vm-gateway-runtime] ${gatewayId}: creating ${input.instanceName}; converging it once Compute finishes`);
      void (async () => {
        await creation.inserted;
        if (creation.failure !== undefined) await deps.wait(VM_CREATION_RETRY_MS);
        creations.delete(gatewayId);
        deps.onVmRuntimeSettled(gatewayId);
      })();
      return new VmCreationPendingError(`VM ${input.instanceName} is being created; converging it once Compute finishes`);
    },
  };
}

async function stoppableVm(deps: VmLifecycleDeps, gatewayId: string, vm: GatewayVmState): Promise<GatewayVmDescription | null> {
  const description = await deps.vm.describe(vm.instanceName, vm.zone);
  if (!description) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${vm.instanceName} is already absent from Compute`);
    return null;
  }
  if (!vm.instanceId || description.instanceId !== vm.instanceId) {
    throw new Error(`VM ${description.name}: recorded instance identity changed; refusing to stop`);
  }
  if (boundElsewhere(description, gatewayId)) {
    deps.log(`[vm-gateway-runtime] ${gatewayId}: leaving ${description.name} running: bound to ${description.gatewayId}`);
    return null;
  }
  return description;
}

function vmPauses(deps: VmLifecycleDeps, creations: ReturnType<typeof vmCreations>) {
  const pauses = new Map<string, { ownerUid: string; settled: Promise<void> }>();

  function ownerPauses(ownerUid: string) {
    return [...pauses.values()].filter(pause => pause.ownerUid.toLowerCase() === ownerUid.toLowerCase());
  }

  function assertNoneInFlight(gatewayId: string, ownerUid?: string): void {
    if (pauses.has(gatewayId) || (ownerUid && ownerPauses(ownerUid).length > 0)) {
      throw new VmPausePendingError(`gateway ${gatewayId}: VM pause pending in Compute; fleet will retry`);
    }
  }

  function canDeferPause(description: GatewayVmDescription, stopFor: StopOnPark | null): boolean {
    return needsPark(description) || (stopFor !== null && description.status === "SUSPENDED");
  }

  async function pause(gatewayId: string, defer = false, ownerUid?: string): Promise<boolean> {
    const pauseStillDesired = async () => {
      const status = (await deps.store.gateways.roots.get(gatewayId))?.desiredStatus;
      return status !== "running" && status !== "draining";
    };
    assertNoneInFlight(gatewayId, ownerUid);
    await creations.inserted(gatewayId);
    const { data, vm } = await readVmRecord(deps.store, gatewayId);
    const description = vm ? await stoppableVm(deps, gatewayId, vm) : null;
    if (!await pauseStillDesired()) return false;
    if (!vm || !description) return true;
    if (defer && TRANSITIONAL_STATUSES.has(description.status)) {
      throw new VmPausePendingError(`VM ${description.name} is still ${description.status.toLowerCase()}`);
    }
    const stopFor = readStopOnPark(data);
    const execute = async () => {
      const parked = await parkVmInstance(deps, gatewayId, description, vm, { reason: "operator", ...(stopFor ? { stopFor } : {}) });
      await recordVmObservation(deps, gatewayId, { vm: parked }, "pause", description.instanceId);
      await deps.reconcileRoutes();
    };
    const owner = parkedVmOwner(data, description) ?? ownerUid;
    if (owner && creations.isDeleting(owner)) throw new Error(`the VM of ${owner} is being deleted`);
    if (!defer || !owner || !canDeferPause(description, stopFor)) {
      await execute();
      return pauseStillDesired();
    }
    assertNoneInFlight(gatewayId, owner);
    const settled = execute().then(() => {
      pauses.delete(gatewayId);
      deps.onVmRuntimeSettled(gatewayId);
    }, (err: unknown) => {
      pauses.delete(gatewayId);
      deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: pause failed: ${errorMessage(err)}; retrying on the next converge`);
    });
    pauses.set(gatewayId, { ownerUid: owner, settled });
    throw new VmPausePendingError(`VM ${description.name} is parking; converging it once Compute finishes`);
  }
  return {
    pause,
    assertNoneInFlight,
    has: (gatewayId: string) => pauses.has(gatewayId),
    waitForOwner: (ownerUid: string) => Promise.all(ownerPauses(ownerUid).map(current => current.settled)),
  };
}

interface EnsureVmOperations {
  assertNoneInFlight(gatewayId: string, ownerUid: string): void;
  acquireVm(gatewayId: string, ownerUid: string, input: CreateGatewayVmInput): Promise<GatewayVmDescription>;
  reconcileVmBinding(gatewayId: string, ownerUid: string, input: CreateGatewayVmInput, description: GatewayVmDescription): Promise<GatewayVmDescription>;
  wakeVm(gatewayId: string, description: GatewayVmDescription): Promise<GatewayVmDescription>;
}

async function verifyOriginalParkedVm(deps: VmLifecycleDeps, input: {
  gatewayId: string; ownerUid: string;
  description: GatewayVmDescription | null; existing: GatewayVmState | null;
  previousInstanceId: unknown; previousBootImageId: unknown;
}): Promise<GatewayVmDescription> {
  const { gatewayId, ownerUid, description, existing, previousInstanceId, previousBootImageId } = input;
  if (!description || !existing || description.instanceId !== existing.instanceId ||
      description.instanceId !== previousInstanceId || description.gatewayId !== gatewayId ||
      description.metadata["octogee-owner-uid"] !== ownerUid) {
    throw new Error("Original parked VM identity changed before recovery");
  }
  const original = await deps.vm.readBootImage(description.name, description.zone);
  if (original.id !== previousBootImageId) throw new Error("Original parked VM boot image changed before recovery");
  return description;
}

async function recoverOriginalParkedVm(deps: VmLifecycleDeps, input: Parameters<typeof verifyOriginalParkedVm>[1] & {
  binding: CreateGatewayVmInput; spec: GatewayVmSpec;
}, wakeVm: EnsureVmOperations["wakeVm"]): Promise<GatewayVmState> {
  const { gatewayId, ownerUid, binding, spec } = input;
  let description = await verifyOriginalParkedVm(deps, input);
  const image = binding.metadata["gateway-image"];
  if (description.metadata["gateway-image"] !== image) {
    if (!PARKED_STATUSES.has(description.status)) throw new Error("Original VM must be parked to change its Gateway image for recovery");
    if (await deps.readDesiredStatus(gatewayId) !== "running") throw new Error("Parked computer recovery no longer requires a boot");
    const stopped = await bindParkedVm(deps, gatewayId, description, binding);
    description = await verifyOriginalParkedVm(deps, { ...input, description: await deps.vm.describe(stopped.name, stopped.zone) });
    if (!STOPPED_STATUSES.has(description.status) || description.metadata["gateway-image"] !== image) {
      throw new Error("Original VM did not converge to the recovery Gateway image while stopped");
    }
  }
  if (PARKED_STATUSES.has(description.status)) {
    if (await deps.readDesiredStatus(gatewayId) !== "running") throw new Error("Parked computer recovery no longer requires a boot");
    await releaseParkedVm(deps.store, ownerUid);
    description = await wakeVm(gatewayId, description);
  }
  if (description.status !== "RUNNING") throw new Error(`Original parked VM is ${description.status}; wait for recovery`);
  return recordEnsuredVm(deps, gatewayId, spec, description);
}

async function verifyParkedPrewarmImage(deps: VmLifecycleDeps, input: {
  gatewayId: string; ownerUid: string; spec: GatewayVmSpec; expectedImageId: string;
  description: GatewayVmDescription | null; existing: GatewayVmState | null; data: VmRuntimeFields | undefined;
}): Promise<void> {
  const { gatewayId, ownerUid, spec, expectedImageId, description, existing, data } = input;
  if ((await deps.vm.readFamilyImage(spec.imageFamily, spec.imageProject)).id !== expectedImageId) {
    throw new Error("Parked computer prewarm boot image is no longer current");
  }
  if (!description || !existing || !PARKED_STATUSES.has(description.status)) return;
  const installed = await deps.vm.readBootImage(description.name, description.zone);
  if (installed.id === expectedImageId) return;
  const protectedRecovery = await prewarmReplacementRecovery(deps, data, ownerUid, gatewayId, existing.instanceId!);
  assertReplacementRecoveryCapacity(protectedRecovery, existing, description);
}

async function retainedHomeVmInput(deps: VmLifecycleDeps, input: CreateGatewayVmInput, at: {
  ownerUid: string; spec: GatewayVmSpec; home: RetainedUserHome; expectedPrewarmImageId?: string;
}): Promise<CreateGatewayVmInput> {
  const { ownerUid, spec, home, expectedPrewarmImageId } = at;
  if (!spec.zones.includes(home.zone)) throw new Error(`User ${ownerUid}: retained home is outside configured zones; migration is required`);
  await deps.vm.verifyDetachedHome(home, ownerUid);
  const selected = await selectRetainedBootImage({ store: deps.store, vm: deps.vm, ownerUid, home, spec });
  if (expectedPrewarmImageId && selected.id !== expectedPrewarmImageId) throw new Error("Parked computer prewarm selected a different retained image");
  return { ...input, zones: [home.zone], retainedHome: home, image: selected, imageProject: selected.project };
}

async function recordEnsuredVm(deps: VmLifecycleDeps, gatewayId: string, spec: GatewayVmSpec, description: GatewayVmDescription): Promise<GatewayVmState> {
  const state = stateFrom(description, deps.now(), null);
  await recordAwakeVm(deps, gatewayId, { runtime: "gce-vm", vmSpec: spec, vm: state });
  return state;
}

async function ensureSnapshotBackedVm(deps: VmLifecycleDeps, request: {
  gatewayId: string; ownerUid: string; spec: GatewayVmSpec; input: CreateGatewayVmInput;
  archive: NonNullable<PlatformUserRecord["home"]["homeArchive"]>;
}, operations: EnsureVmOperations): Promise<GatewayVmState> {
  const { archive, gatewayId, ownerUid, spec, input } = request;
  if ((archive.phase !== "archived" && archive.phase !== "restoring") || !archive.snapshot || !archive.bootDisk) {
    throw new Error("User home archive requires explicit snapshot recovery");
  }
  const description = await restoreArchivedHome({ ...deps,
    rebind: description => operations.reconcileVmBinding(gatewayId, ownerUid, input, description),
  }, { gatewayId, ownerUid }, spec, input);
  const retainedHome = await readRetainedUserHome(deps.store, ownerUid);
  if (!retainedHome) throw new Error("Restored home ownership was not recorded");
  return finishEnsuredVm(deps, { gatewayId, ownerUid, spec, description, input, recovery: null, retainedHome }, operations);
}

function unhandledHomeArchive(owner: PlatformUserRecord | null) {
  const archive = owner?.home.homeArchive;
  return archive?.phase === "restored" ? undefined : archive;
}

function parkedPrewarmBootImage(prewarm: Awaited<ReturnType<typeof readActiveParkedPrewarm>>, output?: Record<string, unknown>): string | undefined {
  return prewarm && output?.prewarmState === "booting" ? parkedPrewarmInput(prewarm).bootImageId : undefined;
}

function assertGuestReleaseRoot(root: GatewayRoot | null, prewarm: ActiveParkedPrewarm): void {
  if (!root || ![
    root.desiredStatus === "running", root.retirementClaim == null, root.desiredRelease === prewarm.output?.release,
    root.updatedBy === prewarm.id || (root.updatedBy === "converge-gateway" && root.liveRelease === root.desiredRelease),
  ].every(Boolean)) throw new Error("Retained guest release custody changed before wake");
}

async function assertGuestReleaseDisks(vm: VmLifecycleDeps["vm"], description: GatewayVmDescription, ownerUid: string, instanceId: string, expected: NonNullable<ReturnType<typeof readRetainedGuestDisks>>): Promise<void> {
  const actual = await vm.readAttachedGuestDisks(description.name, description.zone, ownerUid, instanceId);
  if (!isDeepStrictEqual(expected, actual)) throw new Error("The guest release VM disks changed");
}

async function ensureRetainedGuestReleaseVm(deps: VmLifecycleDeps, input: {
  gatewayId: string; ownerUid: string; description: GatewayVmDescription | null; prewarm: ActiveParkedPrewarm; spec: GatewayVmSpec;
}, wakeVm: EnsureVmOperations["wakeVm"]): Promise<GatewayVmState> {
  const { gatewayId, ownerUid, prewarm, spec } = input;
  let { description } = input;
  const expected = readRetainedGuestDisks(prewarm.output?.guestDisks);
  const instanceId = prewarm.output?.previousInstanceId;
  if (!expected || typeof instanceId !== "string" || !description ||
    ![description.instanceId === instanceId, description.gatewayId === gatewayId, description.metadata["octogee-owner-uid"] === ownerUid].every(Boolean)) {
    throw new Error("Guest release requires the same retained owner VM");
  }
  await assertGuestReleaseDisks(deps.vm, description, ownerUid, instanceId, expected);
  const [root, owner] = await Promise.all([deps.store.gateways.roots.get(gatewayId), deps.store.users.records.get(ownerUid)]);
  assertGuestReleaseRoot(root, prewarm);
  if (owner?.home.homeDisk?.id !== expected.homeDiskId) throw new Error("Retained guest release home custody changed before wake");
  if (canRetrySpot(description, spec.provisioningModel)) {
    description = await retrySpot(deps, description);
    await assertGuestReleaseDisks(deps.vm, description, ownerUid, instanceId, expected);
    assertGuestReleaseRoot(await deps.store.gateways.roots.get(gatewayId), prewarm);
  }
  if (PARKED_STATUSES.has(description.status)) description = await wakeVm(gatewayId, description);
  if (description.instanceId !== instanceId || description.status !== "RUNNING") {
    throw new Error("Guest release did not wake the retained owner VM");
  }
  return recordEnsuredVm(deps, gatewayId, spec, description);
}

async function readBoundPrewarm(
  store: PlatformStateStore, ownerUid: string, gatewayId: string, owner: PlatformUserRecord | null,
): Promise<ActiveParkedPrewarm | null> {
  const pending = await readActiveParkedPrewarm(store, ownerUid);
  if (pending?.gatewayId !== gatewayId) return null;
  const lease = owner?.activationLease;
  if (pending.input?.mode === GUEST_RELEASE_MODE && pending.output?.prewarmState === "handoff" && lease?.targetGatewayId === gatewayId &&
    typeof pending.input.generation === "number" && lease.generation > pending.input.generation) return null;
  return pending;
}

async function locateOwnerVm(deps: VmLifecycleDeps, ownerUid: string, existing: GatewayVmState | null): Promise<GatewayVmDescription | null> {
  const recorded = existing ? await deps.vm.describe(existing.instanceName, existing.zone) : null;
  if (recorded) return recorded;
  // Completed rebuilds retain older VMs with the same owner labels. Only the
  // parked generation can identify the user's current computer in that set.
  const parked = await readParkedVm(deps.store, ownerUid);
  if (parked) {
    const vm = await deps.vm.describe(parked.instanceName, parked.zone);
    if (vm) {
      const labels = vm.labels.purpose === REBUILD_VM_PURPOSE
        ? rebuildVmLabels(deps.environment, ownerUid)
        : ownerVmLabels(deps.environment, ownerUid);
      if (vm.instanceId !== parked.instanceId || vm.name !== parked.instanceName || vm.zone !== parked.zone ||
          vm.metadata["octogee-owner-uid"] !== ownerUid || Object.entries(labels).some(([key, value]) => vm.labels[key] !== value)) {
        throw new Error("parked VM identity or owner differs");
      }
      return vm;
    }
  }
  return deps.vm.findByLabels(ownerVmLabels(deps.environment, ownerUid));
}

type RebuildVmRequest = {
  gatewayId: string; ownerUid: string; root: GatewayRoot | null; owner: PlatformUserRecord | null;
  candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>;
  input: CreateGatewayVmInput; spec: GatewayVmSpec;
};

async function verifyRebuildVmPlacement(deps: VmLifecycleDeps, request: RebuildVmRequest): Promise<PlatformUserRecord> {
  const { gatewayId, root, owner, ownerUid, candidate } = request;
  if (!root || !owner || root.ownerUid !== ownerUid || root.gatewayClass !== "isolated" || root.desiredStatus !== "running" ||
      root.retirementClaim || root.runtimeRestartFence || candidate.uid !== ownerUid) {
    throw new Error("durable rebuild candidate owner or placement changed");
  }
  if (candidate.phase === "promoted") {
    if (owner.gateway?.gatewayId !== gatewayId && owner.activationLease?.targetGatewayId !== gatewayId) {
      throw new Error("promoted durable rebuild VM is outside its active or parked placement");
    }
  } else await verifyPreparingRebuildPlacement(deps, request, owner, root);
  return owner;
}

function reservedRebuildVmMatches({ owner, request: { gatewayId, candidate }, source, target }: {
  owner: PlatformUserRecord; request: RebuildVmRequest;
  source: Awaited<ReturnType<PlatformStateStore["gateways"]["assignments"]["get"]>>;
  target: Awaited<ReturnType<PlatformStateStore["gateways"]["assignments"]["get"]>>;
}): boolean {
  const restore = owner.fences.restoreFence;
  return [restore, source, source?.state === "quiescing", source?.epoch === candidate.sourceAssignmentEpoch,
    source?.updatedByOperationId === restore?.operationId,
    owner.gateway?.gatewayId === candidate.sourceGatewayId,
    restore?.freshRuntimeStores === true, restore?.fromGatewayId === candidate.sourceGatewayId,
    restore?.gatewayId === gatewayId, restore?.assignmentEpoch === candidate.sourceAssignmentEpoch + 1,
    target && target.epoch === restore?.assignmentEpoch,
    target && target.updatedByOperationId === restore?.operationId && target.state === "migrating",
  ].every(Boolean);
}

async function verifyPreparingRebuildPlacement(deps: VmLifecycleDeps, request: RebuildVmRequest,
  owner: PlatformUserRecord, root: GatewayRoot): Promise<void> {
  const { gatewayId, ownerUid, candidate } = request;
  const source = await deps.store.gateways.assignments.get(candidate.sourceGatewayId, ownerUid);
  const restore = owner.fences.restoreFence;
  const isSource = owner.gateway?.gatewayId === candidate.sourceGatewayId && source?.epoch === candidate.sourceAssignmentEpoch;
  const target = restore ? await deps.store.gateways.assignments.get(gatewayId, ownerUid) : null;
  const isFencedTarget = reservedRebuildVmMatches({ owner, request, source, target });
  if (root.desiredRelease !== candidate.targetRelease.release || (!isSource && !isFencedTarget) ||
      !durableRebuildAllowsSourceHome(owner, candidate.sourceGatewayId)) {
    throw new Error("durable rebuild candidate source assignment or home custody changed");
  }
}

async function ensureDurableRebuildVm(deps: VmLifecycleDeps, request: RebuildVmRequest,
  operations: EnsureVmOperations): Promise<GatewayVmState> {
  const { gatewayId, ownerUid, candidate } = request;
  const owner = await verifyRebuildVmPlacement(deps, request);
  const instanceName = rebuildVmName(deps.environment, ownerUid, gatewayId);
  const input = { ...request.input, instanceName, labels: { ...request.input.labels, ...rebuildVmLabels(deps.environment, ownerUid) } };
  let description = await deps.vm.find(instanceName);
  if (!description) {
    if (candidate.instanceId || candidate.home) throw new Error("durable rebuild VM disappeared with a retained home");
    description = await operations.acquireVm(gatewayId, ownerUid, input);
  }
  const located = description;
  if (located.name !== instanceName || located.gatewayId !== gatewayId || !located.instanceId ||
      (candidate.instanceId && candidate.instanceId !== located.instanceId) ||
      Object.entries(input.labels).some(([key, value]) => located.labels[key] !== value)) {
    throw new Error("durable rebuild refuses to adopt another virtual machine");
  }
  if (TRANSITIONAL_STATUSES.has(description.status)) throw new Error("durable rebuild VM is still transitioning");
  description = await operations.reconcileVmBinding(gatewayId, ownerUid, input, description);
  const home = await deps.vm.retainHome(description.name, description.zone, ownerUid);
  verifyRebuildHome(candidate, home, readDurableRebuildHomeDisk(owner.home.homeDisk), instanceName);
  if (PARKED_STATUSES.has(description.status)) {
    if (candidate.phase === "promoted") await releaseParkedVm(deps.store, ownerUid);
    description = await operations.wakeVm(gatewayId, description);
  }
  const state = stateFrom(description, deps.now(), null);
  await recordRebuildVmHome(deps, request, state, home);
  return state;
}

function verifyRebuildHome(candidate: RebuildVmRequest["candidate"], home: RetainedUserHome,
  activeHome: RetainedUserHome | null, instanceName: string): void {
  const active = activeHome?.id === home.id && activeHome.source === home.source;
  const fresh = activeHome?.id !== home.id && activeHome?.source !== home.source && home.name === `${instanceName}-home`;
  const pinned = !candidate.home || (candidate.home.id === home.id && candidate.home.source === home.source);
  if (!pinned || (candidate.phase === "preparing" ? !fresh : !active)) {
    throw new Error("durable rebuild VM attached a different or source home disk");
  }
}

async function recordRebuildVmHome(deps: VmLifecycleDeps, { gatewayId, ownerUid, spec, candidate }: RebuildVmRequest,
  state: GatewayVmState, home: RetainedUserHome): Promise<void> {
  await deps.store.transaction({ label: "durable-rebuild.record-vm-home" }, async tx => {
    const [runtime, currentRoot, owner] = await Promise.all([
      tx.fleetRegistry.get(gatewayId), tx.gateways.roots.get(gatewayId), tx.users.records.get(ownerUid),
    ]);
    const current = readDurableRebuildCandidateHome(runtime);
    if (!runtime || !owner || currentRoot?.desiredStatus !== "running" || currentRoot.ownerUid !== ownerUid ||
        (candidate.phase === "preparing" && !durableRebuildAllowsSourceHome(owner, candidate.sourceGatewayId)) ||
        !isDeepStrictEqual(current, candidate) || (runtime.vm?.instanceId && runtime.vm.instanceId !== state.instanceId)) {
      throw new Error("durable rebuild candidate custody changed while allocating its VM");
    }
    verifyRebuildHome(candidate, home, readDurableRebuildHomeDisk(owner.home.homeDisk), state.instanceName);
    await tx.fleetRegistry.patch(gatewayId, { runtime: "gce-vm", vmSpec: spec, vm: state,
      vmHome: { ...runtime.vmHome, durableRebuildCandidate: { ...candidate, home, instanceId: state.instanceId } },
    }, { revision: runtime.revision });
  });
}

function resumableRebuildCandidate(data: VmRuntimeFields | undefined) {
  if (readDurableRebuildRetiredHome(data)) throw new Error("retired durable rebuild source home cannot resume");
  return readDurableRebuildCandidateHome(data);
}

async function ensureBoundVm(deps: VmLifecycleDeps, request: {
  gatewayId: string; image: string; ownerUid: string | undefined; bridge: string;
}, operations: EnsureVmOperations): Promise<GatewayVmState> {
  const { gatewayId, image, ownerUid, bridge } = request;
  if (!ownerUid) throw new Error(`gateway ${gatewayId}: a gce-vm isolated gateway needs an owner`);
  operations.assertNoneInFlight(gatewayId, ownerUid);
  const [{ data, vm: existing }, owner, root] = await Promise.all([
    readVmRecord(deps.store, gatewayId), deps.store.users.records.get(ownerUid), deps.store.gateways.roots.get(gatewayId),
  ]);
  const spec = recordedSpecInConfiguredZones(data?.vmSpec, deps.vmSpec);
  const input = gatewayVmInstanceInput({ gatewayId, ownerUid, spec, environment: deps.environment, image, bridgeIp: bridge });
  const candidate = resumableRebuildCandidate(data);
  if (candidate) return ensureDurableRebuildVm(deps, { gatewayId, ownerUid, root, owner, candidate, input, spec }, operations);
  const archive = unhandledHomeArchive(owner);
  if (archive) return ensureSnapshotBackedVm(deps, { gatewayId, ownerUid, spec, input, archive }, operations);
  let description = await locateOwnerVm(deps, ownerUid, existing);
  await rearmRestoredHomeForDemand(deps, { gatewayId, ownerUid }, description, owner);
  const prewarm = await readBoundPrewarm(deps.store, ownerUid, gatewayId, owner);
  const prewarmOutput = prewarm?.output;
  if (prewarm?.input?.mode === GUEST_RELEASE_MODE) {
    return ensureRetainedGuestReleaseVm(deps, { gatewayId, ownerUid, description, prewarm, spec }, operations.wakeVm);
  }
  if (prewarmOutput?.prewarmState === "repairing") {
    const { previousInstanceId, previousBootImageId } = prewarmOutput;
    return recoverOriginalParkedVm(deps, { gatewayId, ownerUid, binding: input, spec, description, existing, previousInstanceId, previousBootImageId }, operations.wakeVm);
  }
  const recovery = await requireHomeRecovery(deps, { gatewayId, ownerUid, data, description });
  const expectedPrewarmImageId = parkedPrewarmBootImage(prewarm, prewarmOutput);
  if (expectedPrewarmImageId) await verifyParkedPrewarmImage(deps, { gatewayId, ownerUid, spec, expectedImageId: expectedPrewarmImageId, description, existing, data });
  if (description) description = await prepareParkedUpgrade(deps, { gatewayId, ownerUid, description, spec,
    bind: (parked) => operations.reconcileVmBinding(gatewayId, ownerUid, input, parked),
    prewarm: expectedPrewarmImageId ? prewarm ?? undefined : undefined });
  const prepared = await prepareEnsuredHome(deps, {
    gatewayId, ownerUid, spec, description, input, recovery, expectedPrewarmImageId,
    freshRoot: freshBuilderRoot(root, owner, data, prewarm !== null),
  }, operations.acquireVm);
  return finishEnsuredVm(deps, { gatewayId, ownerUid, spec, recovery, ...prepared }, operations);
}

async function prepareEnsuredHome(deps: VmLifecycleDeps, request: {
  freshRoot: GatewayRoot | null;
  gatewayId: string; ownerUid: string; spec: GatewayVmSpec; description: GatewayVmDescription | null;
  input: CreateGatewayVmInput; recovery: GatewayVmHomeCheckpoint | null; expectedPrewarmImageId?: string;
}, acquireVm: EnsureVmOperations["acquireVm"]) {
  const { gatewayId, ownerUid, spec, recovery, expectedPrewarmImageId } = request;
  let { description, input } = request;
  const retainedHome = await readRetainedUserHome(deps.store, ownerUid);
  if (!description && retainedHome) input = await retainedHomeVmInput(deps, input, { ownerUid, spec, home: retainedHome, expectedPrewarmImageId });
  const root = request.freshRoot;
  if (!description && !retainedHome && !recovery && root?.gatewayClass === "isolated" &&
      root.gatewayId === gatewayId && root.ownerUid === ownerUid && root.desiredStatus === "running") {
    input = await freshBuilderInput(deps, root, input);
  }
  description ??= await acquireVm(gatewayId, ownerUid, recovery && !input.retainedHome
    ? { ...input, metadata: { ...input.metadata, [COMPUTER_HOME_RESTORE_METADATA_KEY]: "checkpoint" } }
    : input);
  return { description, input, retainedHome };
}

async function finishEnsuredVm(deps: VmLifecycleDeps, request: {
  gatewayId: string; ownerUid: string; spec: GatewayVmSpec; description: GatewayVmDescription;
  input: CreateGatewayVmInput; recovery: GatewayVmHomeCheckpoint | null; retainedHome: RetainedUserHome | null;
}, operations: EnsureVmOperations): Promise<GatewayVmState> {
  const { gatewayId, ownerUid, spec, input, recovery, retainedHome } = request;
  let { description } = request;
  await confirmRetainedHome(deps, gatewayId, description, recovery);
  if (TRANSITIONAL_STATUSES.has(description.status)) {
    throw new Error(`VM ${description.name} is still ${description.status.toLowerCase()}; retrying on the next converge`);
  }
  description = await operations.reconcileVmBinding(gatewayId, ownerUid, input, description);
  const home = await recordVmHome(deps, { gatewayId, ownerUid, description, retainedHome, recovery });
  description = await reconcileHomeCapacity(deps, { gatewayId, ownerUid, description, home, spec });
  if (PARKED_STATUSES.has(description.status)) {
    await releaseParkedVm(deps.store, ownerUid);
    description = await operations.wakeVm(gatewayId, description);
  }
  return recordEnsuredVm(deps, gatewayId, spec, description);
}

async function hasExclusiveNativeRecoveryVmFence(store: PlatformStateStore, gatewayId: string): Promise<boolean> {
  const root = await store.gateways.roots.get(gatewayId);
  const kind = root?.runtimeRestartFence?.kind;
  return kind === HELD_NATIVE_OFFLINE_SOURCE_FENCE_KIND || kind === PARKED_DURABLE_REBUILD_ROLLBACK_FENCE;
}

async function readExpiredCandidateRetirement(store: PlatformStateStore, gatewayId: string, data: VmRuntimeFields | undefined) {
  const candidate = readDurableRebuildCandidateHome(data);
  if (candidate?.phase !== "preparing") return null;
  const root = await store.gateways.roots.get(gatewayId);
  return root?.retirementClaim?.operationId === expiredRebuildPreparationRetirementId(gatewayId) ? candidate : null;
}

async function parkExpiredCandidate(deps: VmLifecycleDeps, gatewayId: string, candidate: RebuildVmRequest["candidate"]): Promise<GatewayVmState | null> {
  const instanceName = rebuildVmName(deps.environment, candidate.uid, gatewayId);
  const description = await deps.vm.find(instanceName);
  if (!description) return null;
  assertRebuildCandidateInventory(deps, candidate.uid, description, gatewayId, candidate.instanceId);
  if (description.name !== instanceName || description.metadata["octogee-owner-uid"] !== candidate.uid) {
    throw new Error("Expired rebuild VM identity changed before retirement");
  }
  const home = await deps.vm.retainHome(instanceName, description.zone, candidate.uid);
  const recorded = stateFrom(description, deps.now(), null);
  await deps.store.transaction({ label: "durable-rebuild.inventory-expired-vm" }, async tx => {
    const [root, runtime, owner, empty] = await Promise.all([
      tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId),
      tx.users.records.get(candidate.uid), tx.gateways.assignments.isEmpty(gatewayId),
    ]);
    if (!runtime || !owner || !empty || root?.ownerUid !== candidate.uid || root.desiredStatus !== "retired" ||
        root.retirementClaim?.operationId !== expiredRebuildPreparationRetirementId(gatewayId) ||
        !isDeepStrictEqual(readDurableRebuildCandidateHome(runtime), candidate) ||
        (runtime.vm?.instanceId && runtime.vm.instanceId !== recorded.instanceId)) {
      throw new Error("Expired rebuild preparation changed before its VM could be retired");
    }
    verifyRebuildHome(candidate, home, readDurableRebuildHomeDisk(owner.home.homeDisk), instanceName);
    await tx.fleetRegistry.patch(gatewayId, { vm: recorded, vmHome: {
      ...runtime.vmHome, durableRebuildCandidate: { ...candidate, home, instanceId: recorded.instanceId },
    } }, { revision: runtime.revision });
  });
  if (STOPPED_STATUSES.has(description.status)) return stateFrom(description, deps.now(), "idle");
  await deps.vm.stop(instanceName, description.zone);
  const stopped = verifiedStoppedVm(description, await deps.vm.describe(instanceName, description.zone));
  deps.log(`[vm-gateway-runtime] ${gatewayId}: stopped expired rebuild VM ${instanceName} with its home retained`);
  return stateFrom(stopped, deps.now(), "idle");
}

function createWarmStandbyManager(deps: VmLifecycleDeps) {
  let warmPoolReplenishing: Promise<{ existing: number; created: number }> | null = null;
  let warmVmSeq = 0;

  function warmStandbyName(environment: string): string {
    warmVmSeq += 1;
    const envPart = environment.toLowerCase().replace(/[^a-z0-9-]/g, "").slice(0, 12) || "env";
    return `octogee-warm-${envPart}-${deps.now().toString(36)}-${warmVmSeq}`.slice(0, 63);
  }

  async function runWarmStandbyReplenishment(image: string, targetSize: number): Promise<{ existing: number; created: number }> {
    if (targetSize <= 0 || !deps.vm.listWarmStandby || !deps.vm.createWarmStandby) {
      return { existing: 0, created: 0 };
    }
    const existingVms = await deps.vm.listWarmStandby({
      environment: deps.environment,
      zones: deps.vmSpec.zones,
      machineType: deps.vmSpec.machineType,
      desktop: deps.vmSpec.desktop,
      includeBooting: true,
    });
    const deficit = Math.max(0, targetSize - existingVms.length);
    if (deficit === 0) return { existing: existingVms.length, created: 0 };
    const occupied = await occupiedVmZones(deps.vm, deps.environment);
    let created = 0;
    for (let index = 0; index < deficit; index += 1) {
      const zones = spreadZones(deps.vmSpec.zones, occupied);
      const instanceName = warmStandbyName(deps.environment);
      const result = await deps.vm.createWarmStandby({
        instanceName,
        zones,
        machineType: deps.vmSpec.machineType,
        imageFamily: deps.vmSpec.imageFamily,
        ...(deps.vmSpec.imageProject ? { imageProject: deps.vmSpec.imageProject } : {}),
        diskSizeGb: deps.vmSpec.diskSizeGb,
        bootDiskType: deps.vmSpec.bootDiskType,
        provisioningModel: deps.vmSpec.provisioningModel,
        desktop: deps.vmSpec.desktop,
        serviceAccountEmail: deps.vmSpec.serviceAccountEmail,
        subnetwork: deps.vmSpec.subnetwork,
        environment: deps.environment,
        gatewayImage: image,
      });
      occupied.push(result.description.zone);
      created += 1;
      deps.log(`[vm-gateway-runtime] warm pool replenished ${result.description.name} in ${result.description.zone}`);
    }
    return { existing: existingVms.length, created };
  }

  async function ensureWarmStandbyPool(image: string, opts?: { targetSize?: number }): Promise<{ existing: number; created: number }> {
    const targetSize = opts?.targetSize ?? deps.warmPoolSize ?? warmVmPoolSize(process.env);
    if (targetSize <= 0 || !deps.vm.listWarmStandby || !deps.vm.createWarmStandby) {
      return { existing: 0, created: 0 };
    }
    if (warmPoolReplenishing) return warmPoolReplenishing;
    warmPoolReplenishing = runWarmStandbyReplenishment(image, targetSize).finally(() => {
      warmPoolReplenishing = null;
    });
    return warmPoolReplenishing;
  }

  async function resolveClaimZones(input: CreateGatewayVmInput): Promise<string[]> {
    if (input.retainedHome) return [input.retainedHome.zone];
    if (input.zones.length > 1) return spreadZones(input.zones, await occupiedVmZones(deps.vm, deps.environment));
    return [...input.zones];
  }

  async function tryClaimWarmStandby(gatewayId: string, input: CreateGatewayVmInput): Promise<GatewayVmDescription | null> {
    if (!deps.vm.claimWarmStandby) return null;
    const claimZones = await resolveClaimZones(input);
    const claimed = await deps.vm.claimWarmStandby({
      environment: deps.environment,
      zones: claimZones,
      machineType: input.machineType,
      desktop: input.desktop,
      serviceAccountEmail: input.serviceAccountEmail,
      homeDiskSizeGb: input.homeDiskSizeGb,
      ...(input.retainedHome ? { retainedHome: input.retainedHome } : {}),
      ...(input.image ? { image: input.image } : {}),
      ...(input.imageProject ? { imageProject: input.imageProject } : {}),
      ...(input.metadata[COMPUTER_HOME_RESTORE_METADATA_KEY] === "checkpoint" ? { requireRestoreGate: true } : {}),
      labels: input.labels,
      metadata: input.metadata,
    });
    if (!claimed) return null;
    deps.log(`[vm-gateway-runtime] ${gatewayId}: claimed warm standby ${claimed.name} in ${claimed.zone}`);
    const image = input.metadata["gateway-image"];
    if (image) {
      void ensureWarmStandbyPool(image).catch((err: unknown) => {
        deps.log(`[vm-gateway-runtime] ⚠ warm standby pool replenishment failed: ${errorMessage(err)}`);
      });
    }
    return claimed;
  }

  return { ensureWarmStandbyPool, tryClaimWarmStandby };
}

export function createVmLifecycle(deps: VmLifecycleDeps): VmLifecycle {
  const creations = vmCreations(deps);
  const pauses = vmPauses(deps, creations);

  async function recordVm(gatewayId: string, vm: GatewayVmState | null, what: string): Promise<boolean> {
    return recordVmObservation(deps, gatewayId, { vm }, what);
  }

  async function startVm(gatewayId: string, description: GatewayVmDescription, verb: "started" | "restarted"): Promise<GatewayVmDescription> {
    await assertNoExclusiveNativeRecoveryVmFence(gatewayId);
    const started = await deps.vm.start(description.name, description.zone);
    const after = (await deps.vm.describe(description.name, description.zone)) ?? description;
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${verb} ${description.name} -> ${after.status}${started.fellBackToStandard ? " (on-demand fallback)" : ""}`);
    return after;
  }

  async function wakeVm(gatewayId: string, description: GatewayVmDescription): Promise<GatewayVmDescription> {
    await assertNoExclusiveNativeRecoveryVmFence(gatewayId);
    return description.status === "SUSPENDED" ? resumeVm(deps, gatewayId, description) : startVm(gatewayId, description, "started");
  }

  const { ensureWarmStandbyPool, tryClaimWarmStandby } = createWarmStandbyManager(deps);

  async function acquireVm(gatewayId: string, ownerUid: string, input: CreateGatewayVmInput): Promise<GatewayVmDescription> {
    if (input.retainedHome) await deps.vm.verifyDetachedHome(input.retainedHome, ownerUid);
    const claimed = await tryClaimWarmStandby(gatewayId, input);
    if (claimed) return claimed;
    throw creations.begin(gatewayId, ownerUid, input);
  }


  async function reconcileVmBinding(gatewayId: string, ownerUid: string, input: CreateGatewayVmInput, description: GatewayVmDescription): Promise<GatewayVmDescription> {
    const stampedOwner = description.metadata["octogee-owner-uid"];
    if ((stampedOwner && stampedOwner !== ownerUid) || (description.labels["octogee-owner-uid"] && description.labels["octogee-owner-uid"] !== ownerUid.toLowerCase())) {
      throw new Error(`VM ${description.name}: recorded owner differs; refusing state adoption`);
    }
    if (description.gatewayId !== gatewayId) {
      await assertVmUnbound(deps, gatewayId, description);
      if (!STOPPED_STATUSES.has(description.status)) {
        await deps.vm.stop(description.name, description.zone);
        description = verifiedStoppedVm(description, await deps.vm.describe(description.name, description.zone));
        await assertVmUnbound(deps, gatewayId, description);
        deps.log(`[vm-gateway-runtime] ${gatewayId}: stopped ${description.name} to rebind it from ${description.gatewayId ?? "no gateway"}`);
      }
      description = await reconcileVmIdentity(gatewayId, description, input.serviceAccountEmail);
      await deps.vm.bind(description.name, description.zone, bindingOf(input));
      deps.log(`[vm-gateway-runtime] ${gatewayId}: bound ${description.name} to ${gatewayId} (was ${description.gatewayId ?? "unbound"})`);
      await releaseParkedVm(deps.store, ownerUid);
      description = (await deps.vm.describe(description.name, description.zone)) ?? description;
    } else {
      description = await reconcileVmIdentity(gatewayId, description, input.serviceAccountEmail);
      description = await prepareDesktopChange(gatewayId, description, input.desktop);
      const gatewayImageChanged = !sameGuestImageRef(description.metadata["gateway-image"] ?? "", input.metadata["gateway-image"]);
      const otherMetadataChanged = ["octogee-api-url", "octogee-owner-uid", COMPUTER_DESKTOP_METADATA_KEY].some(key => description.metadata[key] !== input.metadata[key]);
      if (gatewayImageChanged || otherMetadataChanged) {
        description = await bindParkedVm(deps, gatewayId, description, input);
        deps.log(`[vm-gateway-runtime] ${gatewayId}: refreshed bootstrap metadata for ${description.name}`);
      }
    }
    return description;
  }

  async function prepareDesktopChange(gatewayId: string, description: GatewayVmDescription, desktop: GatewayVmDesktop): Promise<GatewayVmDescription> {
    const booted = bootedDesktop(description);
    if (booted === desktop) return description;
    if (!PARKED_STATUSES.has(description.status)) {
      throw new Error(`VM ${description.name}: runs desktop ${booted}, its tier now wants ${desktop}; pause and resume to apply the tier capacity`);
    }
    return stopSuspendedVm(deps, gatewayId, description, `boot it into the ${desktop} desktop`);
  }

  async function reconcileVmIdentity(gatewayId: string, description: GatewayVmDescription, email: string): Promise<GatewayVmDescription> {
    if (hasVmIdentity(description, email)) return description;
    const error = vmIdentityPrerequisiteError(description, email);
    if (error) throw new Error(error);
    const stopped = await stopSuspendedVm(deps, gatewayId, description, "repair its identity");
    await deps.vm.setServiceAccount(stopped.name, stopped.zone, email);
    deps.log(`[vm-gateway-runtime] ${stopped.name}: reconciled parked VM identity before activation`);
    return stopped;
  }

  async function assertNoExclusiveNativeRecoveryVmFence(gatewayId: string): Promise<void> {
    if (await hasExclusiveNativeRecoveryVmFence(deps.store, gatewayId)) throw new Error("Native VM is reserved for offline source custody");
  }

  const ensureVm: VmLifecycle["ensureVm"] = async (gatewayId, image, ownerUid, bridge) => {
    await assertNoExclusiveNativeRecoveryVmFence(gatewayId);
    return ensureBoundVm(deps, { gatewayId, image, ownerUid, bridge }, {
      assertNoneInFlight: (id, uid) => {
        pauses.assertNoneInFlight(id, uid);
        creations.assertNoneInFlight(id, uid);
      }, acquireVm, reconcileVmBinding, wakeVm,
    });
  };

  async function parkVm(gatewayId: string, opts: ParkVmOptions = {}): Promise<GatewayVmState | null> {
    if ((await deps.store.gateways.roots.get(gatewayId))?.runtimeRestartFence?.kind === PARKED_DURABLE_REBUILD_ROLLBACK_FENCE) {
      throw new Error("Native VM is reserved for durable rebuild rollback");
    }
    pauses.assertNoneInFlight(gatewayId);
    await creations.inserted(gatewayId);
    const { data, vm } = await readVmRecord(deps.store, gatewayId);
    const expiredCandidate = await readExpiredCandidateRetirement(deps.store, gatewayId, data);
    if (expiredCandidate) return parkExpiredCandidate(deps, gatewayId, expiredCandidate);
    if (!vm) return null;
    const description = await stoppableVm(deps, gatewayId, vm);
    if (!description) return null;
    const ownerUid = parkedVmOwner(data, description);
    const checkpoint = opts.awaitHomeCheckpoint === true && needsPark(description)
      ? await finalHomeCheckpoint(deps, gatewayId, description, data?.vmHome, opts)
      : parkedCheckpointFrom(data?.vmHome);
    const state = await parkVmInstance(deps, gatewayId, description, vm, { reason: "idle", note: ` (checkpoint ${checkpoint.outcome})` });
    const parked: ParkedVmState = { ...state, parkedCheckpoint: checkpoint };
    if (!readDurableRebuildRetiredHome(data) && readDurableRebuildCandidateHome(data)?.phase !== "preparing") {
      await recordParkedVm(deps, gatewayId, ownerUid, parked, (await readVmRecord(deps.store, gatewayId)).data);
    }
    return parked;
  }

  async function mayRecoverUnreachable(gatewayId: string, runtime: unknown, state: GatewayVmState | null): Promise<boolean> {
    if (await hasExclusiveNativeRecoveryVmFence(deps.store, gatewayId)) return false;
    if (resolveGatewayRuntime(runtime) !== "gce-vm") return false;
    if (state?.stopReason && FLEET_CONTROLLER_STOP_REASONS.has(state.stopReason)) return false;
    return await deps.readDesiredStatus(gatewayId) === "running";
  }

  async function recoverUnreachable(gatewayId: string): Promise<void> {
    const { data, vm } = await readVmRecord(deps.store, gatewayId);
    if (readDurableRebuildRetiredHome(data)) return;
    if (!(await mayRecoverUnreachable(gatewayId, data?.runtime, vm))) return;
    const description = vm ? await deps.vm.describe(vm.instanceName, vm.zone) : null;
    if (!description) return recoverUnlocatedVm(gatewayId, data, vm);
    if (!vm) return;
    if (boundElsewhere(description, gatewayId)) {
      deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: ${description.name} is bound to ${description.gatewayId}; not restarting it for ${gatewayId}`);
      return;
    }
    if (STOPPED_STATUSES.has(description.status)) {
      const preferredModel = data?.vmSpec?.provisioningModel ?? deps.vmSpec.provisioningModel;
      await restartPreempted(gatewayId, vm, description, preferredModel);
      return;
    }
    if (description.status === "STOPPING") {
      if (sameObservation(vm, description, "preempted")) return;
      await recordVm(gatewayId, stateFrom(description, deps.now(), "preempted"), "preempted");
      deps.log(`[vm-gateway-runtime] ${gatewayId}: ${description.name} is being stopped by Compute; restarting once it is TERMINATED`);
      return;
    }
    if (description.status === "SUSPENDED") {
      deps.log(`[vm-gateway-runtime] ⚠ ${gatewayId}: ${description.name} is SUSPENDED outside the fleet controller; not resuming it`);
      return;
    }
    await recordRunningAgain(gatewayId, vm, description);
  }

  async function recoverUnlocatedVm(gatewayId: string, data: VmRuntimeFields | undefined, vm: GatewayVmState | null): Promise<void> {
    if (readDurableRebuildCandidateHome(data)) throw new Error("durable rebuild VM requires its own home recovery");
    await recoverMissingReplacement(deps, { gatewayId, data, vm, ensureVm });
  }

  async function restartPreempted(gatewayId: string, lastSeen: GatewayVmState, description: GatewayVmDescription, preferredModel: GatewayVmSpec["provisioningModel"]): Promise<void> {
    const retry = canRetrySpot(description, preferredModel);
    if (retry && (!lastSeen.instanceId || description.instanceId !== lastSeen.instanceId || description.gatewayId !== gatewayId)) {
      throw new Error(`VM ${description.name}: Spot retry requires the same stopped gateway VM`);
    }
    if (!(await recordVm(gatewayId, stateFrom(description, deps.now(), "preempted"), "preempted"))) return;
    if (retry) {
      await assertNoExclusiveNativeRecoveryVmFence(gatewayId);
      description = await retrySpot(deps, description);
    }
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${description.name} was preempted (${description.status}); restarting`);
    const after = await startVm(gatewayId, description, "restarted");
    await recordVm(gatewayId, stateFrom(after, deps.now(), null), "restart");
    await deps.reconcileRoutes();
  }

  async function recordRunningAgain(gatewayId: string, vm: GatewayVmState, description: GatewayVmDescription): Promise<void> {
    if (sameObservation(vm, description, null)) return;
    if (!(await recordVm(gatewayId, stateFrom(description, deps.now(), null), "running"))) return;
    await deps.reconcileRoutes();
    deps.log(`[vm-gateway-runtime] ${gatewayId}: ${description.name} is ${description.status} again at ${description.internalIp ?? "no-ip"}`);
  }


  return {
    readDeploymentPrerequisiteError: (gatewayId) => readVmDeploymentPrerequisiteError(deps, gatewayId),
    detectPreemption: (gatewayId, sinceMs) => detectVmPreemption(deps, gatewayId, sinceMs),
    ensureWarmStandbyPool,
    ensureVm, parkVm, pauseVm: pauses.pause, assertVmPauseNotPending: pauses.assertNoneInFlight,
    recoverUnreachable: async (gatewayId) => {
      if (!creations.has(gatewayId) && !pauses.has(gatewayId)) await recoverUnreachable(gatewayId);
    },
    replaceStoppedVm: async (gatewayId, operationId, assertAuthority, options) => {
      pauses.assertNoneInFlight(gatewayId, options?.forceOwnerUid);
      const { data } = await readVmRecord(deps.store, gatewayId);
      if (readDurableRebuildCandidateHome(data) || readDurableRebuildRetiredHome(data)) {
        throw new Error("durable rebuild VM replacement requires custody-aware home recovery");
      }
      return replaceStoppedVm(deps, gatewayId, operationId, assertAuthority, options);
    },
    deleteVm: (ownerUid) => creations.deleting(ownerUid, async () => {
      await pauses.waitForOwner(ownerUid);
      return deleteOwnedVm(deps, ownerUid);
    }),
  };
}

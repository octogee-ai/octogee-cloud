import type { EphemeralGatewayWriterNode } from "@octogee/core/platform-state";
import { sameGuestImageRef, type RetainedGuestDisks } from "@octogee/core/isolated-gateway-lifecycle";
import { createVmHomeClient } from "./compute-home.js";
import { createVmHomeSnapshotClient, type ArchivedBootDisk, type RestoreHomeFromSnapshotInput, type SnapshotStoppedHomeInput } from "./compute-home-snapshot.js";
import type { GatewayVmBootDiskType, GatewayVmDesktop, GatewayVmProvisioningModel, RetainedUserHome, RetainedUserHomeSnapshot } from "@octogee/shared/types/glm";
import type { ComputeInstanceIdentity } from "./compute-instance-termination.js";

export interface ComputeRequest {
  (opts: { url: string; method: string; body?: unknown }): Promise<{ status: number; data?: unknown }>;
}

export interface GatewayVmClientDeps {
  request: ComputeRequest;
  projectId: string;
  log: (msg: string) => void;
  wait: (ms: number) => Promise<void>;
  now: () => number;
  journalMachineType?: (input: { instanceName: string; zone: string; machineType: string }, action: () => Promise<void>) => Promise<void>;
  journalProvisioningModel?: (input: { instanceName: string; zone: string; provisioningModel: GatewayVmProvisioningModel }, action: () => Promise<void>) => Promise<void>;
  journalHomeResize?: (input: { home: RetainedUserHome; ownerUid: string; sizeGb: number }, action: () => Promise<void>) => Promise<void>;
  operationTimeoutMs?: number;
  pollIntervalMs?: number;
}

export async function ephemeralComputeWriterExcluded(
  projectId: string,
  compute: Pick<GatewayVmClient, "describe">,
  writer: EphemeralGatewayWriterNode,
  confirmTermination?: (instance: ComputeInstanceIdentity) => Promise<boolean>,
): Promise<boolean> {
  const match = /^gce:\/\/([a-z][a-z0-9-]+)\/([a-z][a-z0-9-]+)\/([a-z][a-z0-9-]+)$/u.exec(writer.providerId);
  if (!match || match[1] !== projectId || !/^\d+$/u.test(writer.instanceId)) return false;
  const [, , zone, name] = match;
  const instance = await compute.describe(name, zone);
  if (!instance) return confirmTermination?.({ projectId, zone, name, instanceId: writer.instanceId }) ?? false;
  return typeof instance.instanceId === "string" && /^\d+$/u.test(instance.instanceId) && instance.instanceId !== writer.instanceId;
}

export interface CreateGatewayVmInput {
  instanceName: string;
  zones: readonly string[];
  machineType: string;
  imageFamily: string;
  imageProject?: string;
  diskSizeGb: number;
  bootDiskType: GatewayVmBootDiskType;
  homeDiskSizeGb: number;
  retainedHome?: RetainedUserHome;
  image?: ComputeImageRef;
  provisioningModel: GatewayVmProvisioningModel;
  desktop: GatewayVmDesktop;
  serviceAccountEmail: string;
  subnetwork: string;
  labels: Record<string, string>;
  metadata: Record<string, string>;
}

export interface GatewayVmDescription {
  machineType: string | null;
  name: string;
  zone: string;
  status: string;
  instanceId: string | null;
  internalIp: string | null;
  provisioningModel: GatewayVmProvisioningModel | null;
  gatewayId: string | null;
  labels: Record<string, string>;
  metadata: Record<string, string>;
  lastStartedAt: number | null;
  serviceAccounts: Array<{ email: string; scopes: string[] }>;
}

export interface ListGatewayVmsInput {
  labels: Record<string, string>;
}

export interface StartGatewayVmResult {
  fellBackToStandard: boolean;
}

export interface BindGatewayVmInput {
  labels: Record<string, string>;
  metadata: Record<string, string>;
}

export interface ComputeImageRef {
  name: string;
  id: string;
  homeAdmission?: true;
  restoreGate?: true;
}

export const COMPUTER_HOME_RESTORE_METADATA_KEY = "octogee-home-restore";
export const WARM_POOL_LABEL_KEY = "octogee-warm-pool";
export const WARM_POOL_STANDBY_VALUE = "standby";
export const WARM_POOL_CLAIMED_VALUE = "claimed";
export const WARM_CLAIMED_KEY = "octogee-claimed";
export const WARM_VM_POOL_SIZE_ENV = "OCTOGEE_WARM_VM_POOL_SIZE";

export function warmVmPoolSize(env: NodeJS.ProcessEnv = process.env): number {
  const raw = env[WARM_VM_POOL_SIZE_ENV]?.trim();
  if (!raw) return 0;
  const parsed = Number(raw);
  if (!Number.isSafeInteger(parsed) || parsed < 0) return 0;
  return parsed;
}

export function warmStandbyVmLabels(environment: string): Record<string, string> {
  return {
    [WARM_POOL_LABEL_KEY]: WARM_POOL_STANDBY_VALUE,
    [WARM_CLAIMED_KEY]: "false",
    "octogee-environment": environment,
    purpose: "octogee-computer",
  };
}

export interface CreateWarmStandbyVmInput {
  instanceName: string;
  zones: readonly string[];
  machineType: string;
  imageFamily: string;
  imageProject?: string;
  diskSizeGb: number;
  bootDiskType: GatewayVmBootDiskType;
  provisioningModel: GatewayVmProvisioningModel;
  desktop: GatewayVmDesktop;
  serviceAccountEmail: string;
  subnetwork: string;
  environment: string;
  gatewayImage: string;
}

export interface ListWarmStandbyVmsInput {
  environment: string;
  zones?: readonly string[];
  machineType?: string;
  desktop?: GatewayVmDesktop;
  includeBooting?: boolean;
}

export interface ClaimWarmStandbyInput {
  environment: string;
  zones: readonly string[];
  machineType: string;
  desktop: GatewayVmDesktop;
  serviceAccountEmail: string;
  homeDiskSizeGb: number;
  retainedHome?: RetainedUserHome;
  image?: ComputeImageRef;
  imageProject?: string;
  requireRestoreGate?: boolean;
  labels: Record<string, string>;
  metadata: Record<string, string>;
}

export interface CreateGatewayVmResult {
  description: GatewayVmDescription;
  provisioningModel: GatewayVmProvisioningModel;
  fellBackToStandard: boolean;
  alreadyExisted: boolean;
}

export interface BootReplacementWindow {
  instanceName: string;
  zone: string;
  previousInstanceId: string;
  instanceId: string;
  startedAt: number;
  endedAt: number;
}

export interface GuestAgentImageUpdate {
  instanceId: string;
  ownerUid: string;
  gatewayId: string;
  image: string;
}

export interface GatewayVmClient {
  snapshotStoppedHome(input: SnapshotStoppedHomeInput): Promise<RetainedUserHomeSnapshot | null>;
  restoreHomeFromSnapshot(input: RestoreHomeFromSnapshotInput): Promise<RetainedUserHome | null>;
  verifyHomeSnapshot(snapshot: RetainedUserHomeSnapshot, ownerUid: string): Promise<void>;
  eraseHomeSnapshot(snapshot: RetainedUserHomeSnapshot, ownerUid: string): Promise<boolean>;
  readArchiveBootDisk(input: SnapshotStoppedHomeInput): Promise<ArchivedBootDisk>;
  archiveDisksAbsent(home: RetainedUserHome, boot: ArchivedBootDisk): Promise<boolean>;
  expandHome(home: RetainedUserHome, ownerUid: string, sizeGb: number): Promise<RetainedUserHome>;
  retainHome(instanceName: string, zone: string, ownerUid: string): Promise<RetainedUserHome>;
  readAttachedGuestDisks(instanceName: string, zone: string, ownerUid: string, instanceId: string, expectedHomeName?: string): Promise<RetainedGuestDisks>;
  verifyDetachedHome(home: RetainedUserHome, ownerUid: string): Promise<void>;
  deleteRetainedHome(home: RetainedUserHome, ownerUid: string): Promise<void>;
  deleteRetainingHome(instanceName: string, zone: string, ownerUid: string, home: RetainedUserHome, instanceId: string): Promise<void>;
  create(input: CreateGatewayVmInput): Promise<CreateGatewayVmResult>;
  describe(instanceName: string, zone: string): Promise<GatewayVmDescription | null>;
  find(instanceName: string): Promise<GatewayVmDescription | null>;
  findByLabels(labels: Record<string, string>): Promise<GatewayVmDescription | null>;
  list(input: ListGatewayVmsInput): Promise<GatewayVmDescription[]>;
  bind(instanceName: string, zone: string, input: BindGatewayVmInput): Promise<void>;
  updateGuestAgentImage(instanceName: string, zone: string, input: GuestAgentImageUpdate): Promise<void>;
  setServiceAccount(instanceName: string, zone: string, email: string): Promise<void>;
  setMachineType(instanceName: string, zone: string, machineType: string): Promise<void>;
  setProvisioningModel(instanceName: string, zone: string, provisioningModel: GatewayVmProvisioningModel): Promise<void>;
  stop(instanceName: string, zone: string): Promise<void>;
  start(instanceName: string, zone: string): Promise<StartGatewayVmResult>;
  suspend(instanceName: string, zone: string): Promise<void>;
  resume(instanceName: string, zone: string): Promise<StartGatewayVmResult>;
  delete(instanceName: string, zone: string): Promise<boolean>;
  lastPreemptedAt(instanceName: string, zone: string): Promise<number | null>;
  verifyBootReplacement(window: BootReplacementWindow): Promise<boolean>;
  readBootImage(instanceName: string, zone: string): Promise<ComputeImageRef>;
  readFamilyImage(family: string, project?: string): Promise<ComputeImageRef>;
  readImage(name: string, project?: string): Promise<ComputeImageRef>;
  listWarmStandby?(input: ListWarmStandbyVmsInput): Promise<GatewayVmDescription[]>;
  createWarmStandby?(input: CreateWarmStandbyVmInput): Promise<CreateGatewayVmResult>;
  claimWarmStandby?(input: ClaimWarmStandbyInput): Promise<GatewayVmDescription | null>;
}

export class ComputeOperationError extends Error {
  constructor(
    message: string,
    readonly codes: readonly string[],
  ) {
    super(message);
    this.name = "ComputeOperationError";
  }
}

const ZONE_EXHAUSTED_CODES = new Set([
  "ZONE_RESOURCE_POOL_EXHAUSTED",
  "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS",
]);
export const GATEWAY_VM_NETWORK_TAG = "octogee-computer";
const GATEWAY_ID_METADATA_KEY = "gateway-id";
const DEFAULT_OPERATION_TIMEOUT_MS = 300_000;
const DEFAULT_POLL_INTERVAL_MS = 2_000;

interface ComputeOperation {
  name?: string;
  selfLink?: string;
  status?: string;
  targetLink?: string;
  targetId?: string;
  operationType?: string;
  endTime?: string;
  httpErrorStatusCode?: number;
  insertTime?: string;
  error?: { errors?: Array<{ code?: string; message?: string }> };
}

interface ComputeMetadataItem {
  key?: string;
  value?: string;
}

interface ComputeInstance {
  machineType?: string;
  id?: string;
  name?: string;
  zone?: string;
  status?: string;
  lastStartTimestamp?: string;
  networkInterfaces?: Array<{ networkIP?: string }>;
  scheduling?: { provisioningModel?: string };
  labels?: Record<string, string>;
  labelFingerprint?: string;
  metadata?: { fingerprint?: string; items?: ComputeMetadataItem[] };
  serviceAccounts?: Array<{ email?: string; scopes?: string[] }>;
  disks?: Array<{ boot?: boolean; source?: string; deviceName?: string; autoDelete?: boolean }>;
}

interface ComputeDisk {
  sourceImage?: string;
  sourceImageId?: string;
}

interface ComputeImage {
  name?: string;
  id?: string;
  labels?: Record<string, string>;
}

interface ComputeOperationList {
  items?: ComputeOperation[];
  nextPageToken?: string;
}

const PREEMPTED_OPERATION_FILTER = 'operationType = "compute.instances.preempted"';

function preemptionOf(instanceName: string, operation: ComputeOperation): number | null {
  if (operation.targetLink?.split("/").at(-1) !== instanceName) return null;
  const at = Date.parse(operation.insertTime ?? "");
  return Number.isFinite(at) ? at : null;
}

interface ComputeAggregatedInstances {
  items?: Record<string, { instances?: ComputeInstance[] }>;
  nextPageToken?: string;
}

function statusOf(err: unknown): number | undefined {
  const e = err as { response?: { status?: number }; code?: number | string } | null;
  const code = e?.response?.status ?? e?.code;
  return typeof code === "number" ? code : undefined;
}

function isProvisioningModel(value: unknown): value is GatewayVmProvisioningModel {
  return value === "SPOT" || value === "STANDARD";
}

function isZoneExhausted(err: unknown): boolean {
  return err instanceof ComputeOperationError && err.codes.some((code) => ZONE_EXHAUSTED_CODES.has(code));
}

async function exhaustedSpot(error: unknown, state: "TERMINATED" | "SUSPENDED", observe: () => Promise<GatewayVmDescription | null>): Promise<boolean> {
  if (!isZoneExhausted(error)) return false;
  const instance = await observe();
  return instance?.status === state && instance.provisioningModel === "SPOT";
}

function schedulingFor(provisioningModel: GatewayVmProvisioningModel): Record<string, unknown> {
  return provisioningModel === "SPOT"
    ? { provisioningModel: "SPOT", instanceTerminationAction: "STOP", automaticRestart: false, onHostMaintenance: "TERMINATE" }
    : { provisioningModel: "STANDARD", automaticRestart: true, onHostMaintenance: "MIGRATE" };
}

function metadataItems(metadata: Record<string, string>): Array<{ key: string; value: string }> {
  return Object.entries(metadata).map(([key, value]) => ({ key, value }));
}

function nonEmpty(value: string | undefined): string | null {
  return typeof value === "string" && value.length > 0 ? value : null;
}

function timestampOf(value: string | undefined): number | null {
  const at = Date.parse(value ?? "");
  return Number.isFinite(at) ? at : null;
}

export function labelFilter(labels: Record<string, string>): string {
  return Object.entries(labels).map(([key, value]) => `(labels.${key} = ${JSON.stringify(value)})`).join(" AND ");
}

function metadataRecord(items: ComputeMetadataItem[] | undefined): Record<string, string> {
  const metadata: Record<string, string> = {};
  for (const item of items ?? []) {
    if (typeof item.key === "string" && item.key.length > 0) metadata[item.key] = item.value ?? "";
  }
  return metadata;
}

function zoneOf(instance: ComputeInstance, fallback: string): string {
  const segment = instance.zone?.split("/").at(-1);
  return segment && segment.length > 0 ? segment : fallback;
}

function carriesLabels(labels: Record<string, string>): (instance: ComputeInstance) => boolean {
  return (instance) => Object.entries(labels).every(([key, value]) => instance.labels?.[key] === value);
}

function ambiguousByName(instanceName: string, matches: ComputeInstance[]): string {
  return `find ${instanceName}: ${matches.length} instances named ${instanceName} (${matches.map((m) => zoneOf(m, "?")).join(", ")})`;
}

function ambiguousByLabels(filter: string, matches: ComputeInstance[]): string {
  const where = matches.map((m) => [m.name ?? "?", "in", zoneOf(m, "?")].join(" ")).join(", ");
  return `find ${filter}: ${matches.length} instances match (${where})`;
}

function describeInstance(instance: ComputeInstance, instanceName: string, zone: string): GatewayVmDescription {
  const model = instance.scheduling?.provisioningModel;
  const metadata = metadataRecord(instance.metadata?.items);
  return {
    machineType: nonEmpty(instance.machineType)?.split("/").at(-1) ?? null,
    name: instance.name ?? instanceName,
    zone,
    status: instance.status ?? "UNKNOWN",
    instanceId: nonEmpty(instance.id),
    internalIp: instance.networkInterfaces?.[0]?.networkIP ?? null,
    provisioningModel: isProvisioningModel(model) ? model : null,
    gatewayId: nonEmpty(metadata[GATEWAY_ID_METADATA_KEY]),
    labels: { ...(instance.labels ?? {}) },
    metadata,
    lastStartedAt: timestampOf(instance.lastStartTimestamp),
    serviceAccounts: (instance.serviceAccounts ?? []).map((account) => ({
      email: account.email ?? "", scopes: account.scopes ?? [],
    })),
  };
}

interface VmPlacement {
  outcome: "created" | "exists";
  zone: string;
  provisioningModel: GatewayVmProvisioningModel;
  fellBackToStandard: boolean;
}

type InsertInZone = (zone: string, model: GatewayVmProvisioningModel) => Promise<"created" | "exists">;

function modelAttempts(model: GatewayVmProvisioningModel): GatewayVmProvisioningModel[] {
  return model === "SPOT" ? ["SPOT", "STANDARD"] : [model];
}

// Zonal capacity is not the region's: a stockout walks the zones in the
// caller's order, and spot pays the ~4x on-demand rate only once every zone
// has refused it.
async function placeAcrossZones(input: CreateGatewayVmInput, insert: InsertInZone, log: (msg: string) => void): Promise<VmPlacement> {
  const attempts = modelAttempts(input.provisioningModel).flatMap((model) => input.zones.map((zone) => ({ model, zone })));
  let lastError: unknown;
  for (const [index, { model, zone }] of attempts.entries()) {
    try {
      const outcome = await insert(zone, model);
      return { outcome, zone, provisioningModel: model, fellBackToStandard: model !== input.provisioningModel };
    } catch (err) {
      if (!isZoneExhausted(err)) throw err;
      lastError = err;
      const next = attempts[index + 1];
      if (next) {
        const retry = next.model === "STANDARD" && model === "SPOT" ? "on-demand" : next.model;
        log(`[gateway-vm] ${input.instanceName}: ${model} capacity exhausted in ${zone}; retrying ${retry} in ${next.zone}`);
      }
    }
  }
  throw lastError;
}

export const VM_HOME_DISK_DEVICE_NAME = "octogee-home";

export const GATEWAY_VM_ACCESS_SCOPES = [
  "https://www.googleapis.com/auth/cloud-platform",
  "https://www.googleapis.com/auth/userinfo.email",
] as const;

export function hasVmIdentity(description: GatewayVmDescription, email: string): boolean {
  return description.serviceAccounts.some((account) =>
    account.email === email && GATEWAY_VM_ACCESS_SCOPES.every((scope) => account.scopes.includes(scope)),
  );
}

export function warmStandbyInsertBody(
  projectId: string,
  input: CreateWarmStandbyVmInput,
  zone: string,
  provisioningModel: GatewayVmProvisioningModel,
  image: ComputeImageRef,
): Record<string, unknown> {
  return {
    name: input.instanceName,
    machineType: `zones/${zone}/machineTypes/${input.machineType}`,
    disks: [
      {
        boot: true,
        autoDelete: true,
        initializeParams: {
          sourceImage: `projects/${input.imageProject ?? projectId}/global/images/${image.name}`,
          diskSizeGb: String(input.diskSizeGb),
          diskType: `zones/${zone}/diskTypes/${input.bootDiskType}`,
        },
      },
    ],
    networkInterfaces: [{ subnetwork: input.subnetwork }],
    serviceAccounts: [
      { email: input.serviceAccountEmail, scopes: [...GATEWAY_VM_ACCESS_SCOPES] },
    ],
    scheduling: schedulingFor(provisioningModel),
    shieldedInstanceConfig: { enableSecureBoot: false, enableVtpm: true, enableIntegrityMonitoring: true },
    tags: { items: [GATEWAY_VM_NETWORK_TAG] },
    labels: warmStandbyVmLabels(input.environment),
    metadata: {
      items: metadataItems({
        [WARM_CLAIMED_KEY]: "false",
        "octogee-environment": input.environment,
        "octogee-computer-desktop": input.desktop,
        "gateway-image": input.gatewayImage,
      }),
    },
  };
}

export function instanceInsertBody(
  projectId: string,
  input: CreateGatewayVmInput,
  zone: string,
  provisioningModel: GatewayVmProvisioningModel,
  image: ComputeImageRef,
): Record<string, unknown> {
  const ownerUid = input.labels["octogee-owner-uid"];
  if (!ownerUid) throw new Error(`${input.instanceName}: a VM needs its octogee-owner-uid label`);
  return {
    name: input.instanceName,
    machineType: `zones/${zone}/machineTypes/${input.machineType}`,
    disks: [
      {
        boot: true,
        autoDelete: true,
        initializeParams: {
          sourceImage: `projects/${input.imageProject ?? projectId}/global/images/${image.name}`,
          diskSizeGb: String(input.diskSizeGb),
          diskType: `zones/${zone}/diskTypes/${input.bootDiskType}`,
        },
      },
      input.retainedHome ? {
        boot: false, autoDelete: false, deviceName: VM_HOME_DISK_DEVICE_NAME,
        source: input.retainedHome.source, mode: "READ_WRITE",
      } : {
        boot: false,
        autoDelete: false,
        deviceName: VM_HOME_DISK_DEVICE_NAME,
        initializeParams: {
          diskName: `${input.instanceName}-home`,
          diskSizeGb: String(input.homeDiskSizeGb),
          diskType: `zones/${zone}/diskTypes/pd-balanced`,
          labels: { "octogee-owner-uid": ownerUid, "octogee-storage": "customer-home" },
        },
      },
    ],
    networkInterfaces: [{ subnetwork: input.subnetwork }],
    serviceAccounts: [
      { email: input.serviceAccountEmail, scopes: [...GATEWAY_VM_ACCESS_SCOPES] },
    ],
    scheduling: schedulingFor(provisioningModel),
    shieldedInstanceConfig: { enableSecureBoot: false, enableVtpm: true, enableIntegrityMonitoring: true },
    tags: { items: [GATEWAY_VM_NETWORK_TAG] },
    labels: input.labels,
    metadata: { items: metadataItems(input.metadata) },
  };
}

async function readLastPreemptedAt(request: ComputeRequest, base: string, instanceName: string, zone: string): Promise<number | null> {
  let latest: number | null = null;
  let pageToken: string | undefined;
  do {
    const params = new URLSearchParams({ filter: PREEMPTED_OPERATION_FILTER });
    if (pageToken) params.set("pageToken", pageToken);
    const res = await request({ url: `${base}/zones/${zone}/operations?${params.toString()}`, method: "GET" });
    const page = (res.data ?? {}) as ComputeOperationList;
    for (const operation of page.items ?? []) {
      const at = preemptionOf(instanceName, operation);
      if (at !== null && (latest === null || at > latest)) latest = at;
    }
    pageToken = nonEmpty(page.nextPageToken) ?? undefined;
  } while (pageToken);
  return latest;
}

async function verifyBootReplacement(request: ComputeRequest, base: string, window: BootReplacementWindow): Promise<boolean> {
  const { zone, instanceName, previousInstanceId, instanceId, startedAt, endedAt } = window;
  const target = `${base.replace("compute.googleapis.com", "www.googleapis.com")}/zones/${zone}/instances/${instanceName}`;
  const params = new URLSearchParams({
    filter: `targetLink eq "${target.replaceAll(".", "\\.")}"`,
    maxResults: "500",
  });
  const res = await request({ url: `${base}/zones/${zone}/operations?${params}`, method: "GET" });
  const page = (res.data ?? {}) as ComputeOperationList;
  if (res.status !== 200 || page.nextPageToken) return false;
  const changes = (page.items ?? []).filter(operation => {
    if (operation.targetLink !== target || (operation.operationType !== "delete" && operation.operationType !== "insert")) return false;
    const at = Date.parse(operation.insertTime ?? "");
    return !Number.isFinite(at) || (startedAt <= at && at <= endedAt);
  });
  const deleted = changes.find(operation => operation.operationType === "delete" && operation.targetId === previousInstanceId);
  const inserted = changes.find(operation => operation.operationType === "insert" && operation.targetId === instanceId);
  if (changes.length !== 2 || !deleted || !inserted) return false;
  return [deleted, inserted].every(operation => {
    const began = Date.parse(operation.insertTime ?? "");
    const ended = Date.parse(operation.endTime ?? "");
    return operation.status === "DONE" && operation.error === undefined && operation.httpErrorStatusCode === undefined && startedAt <= began && began <= ended && ended <= endedAt;
  }) && Date.parse(deleted.endTime ?? "") <= Date.parse(inserted.insertTime ?? "");
}

async function readBootImage(request: ComputeRequest, base: string, instanceName: string, zone: string): Promise<ComputeImageRef> {
  const instance = ((await request({ url: `${base}/zones/${zone}/instances/${instanceName}`, method: "GET" })).data ?? {}) as ComputeInstance;
  const diskName = instance.disks?.find((disk) => disk.boot)?.source?.split("/").at(-1);
  if (!diskName) throw new Error(`boot image of ${instanceName}: compute returned no boot disk`);
  const disk = ((await request({ url: `${base}/zones/${zone}/disks/${diskName}`, method: "GET" })).data ?? {}) as ComputeDisk;
  const name = nonEmpty(disk.sourceImage?.split("/").at(-1));
  const id = nonEmpty(disk.sourceImageId);
  if (!name || !id) throw new Error(`boot image of ${instanceName}: boot disk ${diskName} records no source image`);
  return { name, id };
}

async function readImageRef(request: ComputeRequest, path: string, project: string): Promise<ComputeImageRef> {
  const res = await request({ url: `https://compute.googleapis.com/compute/v1/projects/${project}/global/images/${path}`, method: "GET" });
  const image = (res.data ?? {}) as ComputeImage;
  const name = nonEmpty(image.name);
  const id = nonEmpty(image.id);
  if (!name || !/^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$/u.test(name) || !id || !/^[1-9]\d{0,19}$/u.test(id)) throw new Error(`image ${project}/${path}: compute returned no valid current image`);
  return {
    name, id,
    ...(image.labels?.["home-admission"] === "retained-v1" ? { homeAdmission: true as const } : {}),
    ...(image.labels?.["home-restore"] === "gated-v1" ? { restoreGate: true as const } : {}),
  };
}

async function readFamilyImage(request: ComputeRequest, family: string, project: string): Promise<ComputeImageRef> {
  return readImageRef(request, `family/${family}`, project);
}

function operationWaiter(deps: GatewayVmClientDeps, base: string) {
  const operationTimeoutMs = deps.operationTimeoutMs ?? DEFAULT_OPERATION_TIMEOUT_MS;
  const pollIntervalMs = deps.pollIntervalMs ?? DEFAULT_POLL_INTERVAL_MS;
  return async function waitForOperation(zone: string | null, operation: ComputeOperation, what: string): Promise<void> {
    const name = operation.name;
    if (!name) throw new Error(`${what}: compute returned an operation without a name`);
    const deadline = deps.now() + operationTimeoutMs;
    const scope = zone === null ? "global" : `zones/${zone}`;
    let current = operation;
    while (current.status !== "DONE") {
      if (deps.now() >= deadline) {
        throw new Error(`${what}: operation ${name} did not finish within ${operationTimeoutMs}ms`);
      }
      await deps.wait(pollIntervalMs);
      const res = await deps.request({ url: `${base}/${scope}/operations/${name}`, method: "GET" });
      current = (res.data ?? {}) as ComputeOperation;
    }
    const errors = current.error?.errors ?? [];
    if (errors.length > 0) {
      const codes = errors.map((e) => e.code ?? "UNKNOWN");
      const detail = errors.map((e) => [e.code ?? "UNKNOWN", e.message ?? ""].join(": ")).join("; ");
      throw new ComputeOperationError(`${what}: ${detail}`, codes);
    }
  };
}

async function updateGuestAgentImage(input: {
  request: ComputeRequest; base: string; instance: ComputeInstance | null;
  name: string; zone: string; update: GuestAgentImageUpdate;
}): Promise<ComputeOperation | null> {
  const { request, base, instance, name, zone, update } = input;
  const metadata = metadataRecord(instance?.metadata?.items);
  const fingerprint = instance?.metadata?.fingerprint;
  if (!fingerprint || instance?.id !== update.instanceId || instance.status !== "RUNNING" ||
    metadata["gateway-id"] !== update.gatewayId || metadata["octogee-owner-uid"] !== update.ownerUid ||
    !/@sha256:[a-f0-9]{64}$/u.test(update.image)) throw new Error("Guest agent image update lost VM authority");
  if (sameGuestImageRef(metadata["gateway-image"] ?? "", update.image)) return null;
  const res = await request({
    url: `${base}/zones/${zone}/instances/${name}/setMetadata`, method: "POST",
    body: { fingerprint, items: metadataItems({ ...metadata, "gateway-image": update.image }) },
  });
  return (res.data ?? {}) as ComputeOperation;
}

async function publishGuestAgentImage(input: Parameters<typeof updateGuestAgentImage>[0], waitForOperation: (zone: string, op: ComputeOperation, what: string) => Promise<void>): Promise<void> {
  const operation = await updateGuestAgentImage(input);
  if (operation) await waitForOperation(input.zone, operation, `set guest agent image ${input.name}`);
}

const WARM_BOOTING_STATUSES: ReadonlySet<string> = new Set(["PROVISIONING", "STAGING", "RUNNING"]);
const CAS_CONFLICT_CODES: ReadonlySet<string> = new Set(["CONDITION_NOT_MET", "RESOURCE_IN_USE_BY_ANOTHER_RESOURCE"]);

function isMetadataCasConflict(err: unknown): boolean {
  const status = statusOf(err);
  if (status === 412 || status === 409) return true;
  return err instanceof ComputeOperationError && err.codes.some((code) => CAS_CONFLICT_CODES.has(code));
}

function isWarmStandbyCandidate(
  description: GatewayVmDescription,
  filter: { zones?: readonly string[]; machineType?: string; desktop?: GatewayVmDesktop; includeBooting?: boolean },
): boolean {
  const allowedStatuses = filter.includeBooting ? WARM_BOOTING_STATUSES : new Set(["RUNNING"]);
  if (!allowedStatuses.has(description.status)) return false;
  if (description.labels[WARM_POOL_LABEL_KEY] !== WARM_POOL_STANDBY_VALUE) return false;
  if (description.labels[WARM_CLAIMED_KEY] !== "false") return false;
  if (description.metadata[WARM_CLAIMED_KEY] === "true") return false;
  if (description.gatewayId !== null || nonEmpty(description.metadata["octogee-owner-uid"]) !== null) return false;
  if (filter.zones && !filter.zones.includes(description.zone)) return false;
  if (filter.machineType && description.machineType !== filter.machineType) return false;
  if (filter.desktop && (description.metadata["octogee-computer-desktop"] ?? "omarchy") !== filter.desktop) return false;
  return true;
}

interface WarmStandbyClientCtx {
  deps: GatewayVmClientDeps;
  base: string;
  aggregatedList: (filter: string) => Promise<ComputeInstance[]>;
  readInstance: (instanceName: string, zone: string) => Promise<ComputeInstance | null>;
  describe: (instanceName: string, zone: string) => Promise<GatewayVmDescription | null>;
  waitForOperation: (zone: string | null, operation: ComputeOperation, what: string) => Promise<void>;
}

async function verifyExistingWarmHomeDiskOwner(
  ctx: Pick<WarmStandbyClientCtx, "deps" | "base">,
  zone: string,
  diskName: string,
  ownerLabel: string,
): Promise<void> {
  const res = await ctx.deps.request({ url: `${ctx.base}/zones/${zone}/disks/${diskName}`, method: "GET" });
  const disk = (res.data ?? {}) as { labels?: Record<string, string> };
  if (disk.labels?.["octogee-owner-uid"] !== ownerLabel) {
    throw new Error(`warm home disk ${diskName} belongs to another owner; refusing to attach`);
  }
}

async function deleteCreatedWarmHomeDisk(
  ctx: Pick<WarmStandbyClientCtx, "deps" | "base" | "waitForOperation">,
  zone: string,
  diskName: string,
): Promise<void> {
  try {
    const res = await ctx.deps.request({ url: `${ctx.base}/zones/${zone}/disks/${diskName}`, method: "DELETE" });
    if (res.status !== 404 && res.data) {
      await ctx.waitForOperation(zone, res.data as ComputeOperation, `delete home disk ${diskName}`);
    }
  } catch (err) {
    if (statusOf(err) === 404) return;
    ctx.deps.log(`[gateway-vm] ⚠ failed to delete unattached home disk ${diskName}: ${err instanceof Error ? err.message : String(err)}`);
  }
}

async function ensureWarmHomeDiskSource(
  ctx: Pick<WarmStandbyClientCtx, "deps" | "base" | "waitForOperation">,
  zone: string,
  gatewayId: string,
  ownerLabel: string,
  input: ClaimWarmStandbyInput,
): Promise<{ source: string; createdDiskName: string | null }> {
  if (input.retainedHome) return { source: input.retainedHome.source, createdDiskName: null };
  const diskName = `${gatewayId.toLowerCase()}-home`;
  let existed = false;
  let createdDiskName: string | null = null;
  try {
    const created = await ctx.deps.request({
      url: `${ctx.base}/zones/${zone}/disks`,
      method: "POST",
      body: {
        name: diskName,
        sizeGb: String(input.homeDiskSizeGb),
        type: `zones/${zone}/diskTypes/pd-balanced`,
        labels: { "octogee-owner-uid": ownerLabel, "octogee-storage": "customer-home" },
      },
    });
    if (created.status === 409) {
      existed = true;
    } else {
      await ctx.waitForOperation(zone, (created.data ?? {}) as ComputeOperation, `create home disk ${diskName}`);
      createdDiskName = diskName;
    }
  } catch (err) {
    if (statusOf(err) === 409) existed = true;
    else throw err;
  }
  if (existed) await verifyExistingWarmHomeDiskOwner(ctx, zone, diskName, ownerLabel);
  return { source: `projects/${ctx.deps.projectId}/zones/${zone}/disks/${diskName}`, createdDiskName };
}

function createWarmStandbyVmClient(ctx: WarmStandbyClientCtx) {
  const { deps, base, aggregatedList, readInstance, describe, waitForOperation } = ctx;

  async function listWarmStandby(input: ListWarmStandbyVmsInput): Promise<GatewayVmDescription[]> {
    const labels = warmStandbyVmLabels(input.environment);
    const instances = (await aggregatedList(labelFilter(labels))).filter(carriesLabels(labels));
    return instances
      .map((instance) => describeInstance(instance, instance.name ?? "unknown", zoneOf(instance, "")))
      .filter((description) => isWarmStandbyCandidate(description, input));
  }

  async function createWarmStandby(input: CreateWarmStandbyVmInput): Promise<CreateGatewayVmResult> {
    if (input.zones.length === 0) throw new Error(`${input.instanceName}: no zones to place warm standby VM in`);
    const image = await readFamilyImage(deps.request, input.imageFamily, input.imageProject ?? deps.projectId);
    const placement = await placeAcrossZones(
      { ...input, homeDiskSizeGb: 0, labels: warmStandbyVmLabels(input.environment), metadata: {} },
      async (zone, model) => {
        let res: { status: number; data?: unknown };
        try {
          res = await deps.request({
            url: `${base}/zones/${zone}/instances`,
            method: "POST",
            body: warmStandbyInsertBody(deps.projectId, input, zone, model, image),
          });
        } catch (err) {
          if (statusOf(err) === 409) return "exists";
          throw err;
        }
        if (res.status === 409) return "exists";
        await waitForOperation(zone, (res.data ?? {}) as ComputeOperation, `insert warm standby ${input.instanceName}`);
        return "created";
      },
      deps.log,
    );
    const description = await describe(input.instanceName, placement.zone);
    if (!description) throw new Error(`insert warm standby ${input.instanceName}: instance vanished after ${placement.outcome}`);
    return {
      description,
      provisioningModel: description.provisioningModel ?? placement.provisioningModel,
      fellBackToStandard: placement.fellBackToStandard,
      alreadyExisted: placement.outcome === "exists",
    };
  }

  async function attachWarmHomeDisk(
    instanceName: string,
    zone: string,
    gatewayId: string,
    ownerLabel: string,
    input: ClaimWarmStandbyInput,
  ): Promise<void> {
    const { source, createdDiskName } = await ensureWarmHomeDiskSource(ctx, zone, gatewayId, ownerLabel, input);
    try {
      const attachRes = await deps.request({
        url: `${base}/zones/${zone}/instances/${instanceName}/attachDisk`,
        method: "POST",
        body: { source, deviceName: VM_HOME_DISK_DEVICE_NAME, mode: "READ_WRITE", autoDelete: false },
      });
      await waitForOperation(zone, (attachRes.data ?? {}) as ComputeOperation, `attachDisk ${instanceName}`);
    } catch (err) {
      if (createdDiskName) await deleteCreatedWarmHomeDisk(ctx, zone, createdDiskName);
      throw err;
    }
  }

  async function releaseFailedWarmClaim(instanceName: string, zone: string, ownerUid: string): Promise<void> {
    try {
      const current = await readInstance(instanceName, zone);
      const fp = current?.metadata?.fingerprint;
      if (!current || !fp) return;
      const meta = metadataRecord(current.metadata?.items);
      if (meta["octogee-owner-uid"] !== ownerUid || nonEmpty(meta[GATEWAY_ID_METADATA_KEY]) !== null) return;
      delete meta["octogee-owner-uid"];
      meta[WARM_CLAIMED_KEY] = "false";
      const res = await deps.request({
        url: `${base}/zones/${zone}/instances/${instanceName}/setMetadata`,
        method: "POST",
        body: { fingerprint: fp, items: metadataItems(meta) },
      });
      await waitForOperation(zone, (res.data ?? {}) as ComputeOperation, `release warm claim ${instanceName}`);
    } catch (err) {
      deps.log(`[gateway-vm] ⚠ failed to release warm claim on ${instanceName}: ${err instanceof Error ? err.message : String(err)}`);
    }
  }

  async function candidateBootImageMatches(candidate: GatewayVmDescription, input: ClaimWarmStandbyInput): Promise<boolean> {
    if (!input.image && !input.retainedHome && !input.requireRestoreGate) return true;
    const bootImage = await readBootImage(deps.request, base, candidate.name, candidate.zone);
    if (input.image && bootImage.id !== input.image.id) return false;
    if (!input.retainedHome && !input.requireRestoreGate) return true;
    const fullImage = await readImageRef(deps.request, bootImage.name, input.imageProject ?? deps.projectId);
    if (input.retainedHome && !fullImage.homeAdmission) return false;
    return !input.requireRestoreGate || Boolean(fullImage.restoreGate);
  }

  async function reserveWarmCandidate(
    candidate: GatewayVmDescription,
    ownerUid: string,
    input: ClaimWarmStandbyInput,
  ): Promise<boolean> {
    const fresh = await readInstance(candidate.name, candidate.zone);
    if (!fresh?.metadata?.fingerprint || !fresh.labelFingerprint) return false;
    const freshDesc = describeInstance(fresh, candidate.name, candidate.zone);
    if (!isWarmStandbyCandidate(freshDesc, input) || !hasVmIdentity(freshDesc, input.serviceAccountEmail)) return false;
    if ((fresh.disks ?? []).some((disk) => disk.deviceName === VM_HOME_DISK_DEVICE_NAME)) return false;
    if (!await candidateBootImageMatches(freshDesc, input)) return false;
    const claimMeta = { ...metadataRecord(fresh.metadata.items), "octogee-owner-uid": ownerUid, [WARM_CLAIMED_KEY]: "true" };
    try {
      const claimRes = await deps.request({
        url: `${base}/zones/${candidate.zone}/instances/${candidate.name}/setMetadata`,
        method: "POST",
        body: { fingerprint: fresh.metadata.fingerprint, items: metadataItems(claimMeta) },
      });
      await waitForOperation(candidate.zone, (claimRes.data ?? {}) as ComputeOperation, `claim warm standby ${candidate.name}`);
      return true;
    } catch (err) {
      if (isMetadataCasConflict(err)) {
        deps.log(`[gateway-vm] warm standby ${candidate.name} in ${candidate.zone} lost metadata CAS; trying next candidate`);
        return false;
      }
      throw err;
    }
  }

  async function finalizeWarmCandidateBind(
    candidate: GatewayVmDescription,
    gatewayId: string,
    ownerUid: string,
    ownerLabel: string,
    input: ClaimWarmStandbyInput,
  ): Promise<GatewayVmDescription> {
    try {
      await attachWarmHomeDisk(candidate.name, candidate.zone, gatewayId, ownerLabel, input);
    } catch (err) {
      await releaseFailedWarmClaim(candidate.name, candidate.zone, ownerUid);
      throw err;
    }
    const afterDisk = await readInstance(candidate.name, candidate.zone);
    if (!afterDisk?.labelFingerprint || !afterDisk.metadata?.fingerprint) {
      throw new Error(`claim warm standby ${candidate.name}: instance vanished after claim`);
    }
    const labelsRes = await deps.request({
      url: `${base}/zones/${candidate.zone}/instances/${candidate.name}/setLabels`,
      method: "POST",
      body: {
        labelFingerprint: afterDisk.labelFingerprint,
        labels: { ...input.labels, [WARM_POOL_LABEL_KEY]: WARM_POOL_CLAIMED_VALUE, [WARM_CLAIMED_KEY]: "true" },
      },
    });
    await waitForOperation(candidate.zone, (labelsRes.data ?? {}) as ComputeOperation, `setLabels warm standby ${candidate.name}`);
    const finalMeta = { ...metadataRecord(afterDisk.metadata.items), ...input.metadata, [WARM_CLAIMED_KEY]: "true" };
    const bindRes = await deps.request({
      url: `${base}/zones/${candidate.zone}/instances/${candidate.name}/setMetadata`,
      method: "POST",
      body: { fingerprint: afterDisk.metadata.fingerprint, items: metadataItems(finalMeta) },
    });
    await waitForOperation(candidate.zone, (bindRes.data ?? {}) as ComputeOperation, `bind warm standby ${candidate.name}`);
    const claimed = await describe(candidate.name, candidate.zone);
    if (!claimed) throw new Error(`claim warm standby ${candidate.name}: instance vanished after bind`);
    deps.log(`[gateway-vm] claimed warm standby ${claimed.name} in ${claimed.zone} for ${gatewayId}`);
    return claimed;
  }

  async function claimWarmStandby(input: ClaimWarmStandbyInput): Promise<GatewayVmDescription | null> {
    const ownerLabel = input.labels["octogee-owner-uid"];
    const ownerUid = input.metadata["octogee-owner-uid"] ?? ownerLabel;
    const gatewayId = nonEmpty(input.metadata[GATEWAY_ID_METADATA_KEY]);
    if (!ownerLabel || !ownerUid || !gatewayId || !nonEmpty(input.metadata["octogee-api-url"])) return null;
    const candidates = (await listWarmStandby({
      environment: input.environment,
      zones: input.zones,
      machineType: input.machineType,
      desktop: input.desktop,
    })).filter((candidate) => hasVmIdentity(candidate, input.serviceAccountEmail));
    const ordered = [...candidates].sort((left, right) => input.zones.indexOf(left.zone) - input.zones.indexOf(right.zone));
    for (const candidate of ordered) {
      if (!await reserveWarmCandidate(candidate, ownerUid, input)) continue;
      return finalizeWarmCandidateBind(candidate, gatewayId, ownerUid, ownerLabel, input);
    }
    return null;
  }

  return { listWarmStandby, createWarmStandby, claimWarmStandby };
}

function createVmHomeExtensions(
  deps: GatewayVmClientDeps,
  readInstance: (instanceName: string, zone: string) => Promise<ComputeInstance | null>,
  waitForOperation: (zone: string | null, operation: ComputeOperation, what: string) => Promise<void>,
) {
  return {
    ...createVmHomeSnapshotClient({
      request: deps.request,
      projectId: deps.projectId,
      readInstance,
      waitForGlobalOperation: (operation, what) => waitForOperation(null, operation as ComputeOperation, what),
      waitForOperation: (zone, operation, what) => {
        const receipt = operation as ComputeOperation;
        const globalPath = `projects/${deps.projectId}/global/operations/${receipt.name}`;
        const path = receipt.selfLink?.replace(/^https:\/\/(?:www|compute)\.googleapis\.com\/compute\/v1\//u, "");
        return waitForOperation(path === globalPath ? null : zone, receipt, what);
      },
    }),
    ...createVmHomeClient({
      request: deps.request,
      projectId: deps.projectId,
      readInstance,
      journalHomeResize: deps.journalHomeResize,
      waitForOperation: (zone, operation, what) => waitForOperation(zone, operation as ComputeOperation, what),
    }),
  };
}

async function bindGatewayVmInstance(
  ctx: {
    deps: GatewayVmClientDeps;
    base: string;
    readInstance: (instanceName: string, zone: string) => Promise<ComputeInstance | null>;
    waitForOperation: (zone: string, op: ComputeOperation, action: string) => Promise<void>;
  },
  instanceName: string,
  zone: string,
  input: BindGatewayVmInput,
): Promise<void> {
  const { deps, base, readInstance, waitForOperation } = ctx;
  const instance = await readInstance(instanceName, zone);
  if (!instance) throw new Error(`bind ${instanceName}: instance is absent`);
  if (!instance.labelFingerprint || !instance.metadata?.fingerprint) {
    throw new Error(`bind ${instanceName}: compute returned no label/metadata fingerprint`);
  }
  const labelsRes = await deps.request({
    url: `${base}/zones/${zone}/instances/${instanceName}/setLabels`,
    method: "POST",
    body: { labelFingerprint: instance.labelFingerprint, labels: input.labels },
  });
  await waitForOperation(zone, (labelsRes.data ?? {}) as ComputeOperation, `setLabels ${instanceName}`);
  const merged = new Map<string, string>();
  for (const item of instance.metadata.items ?? []) {
    if (typeof item.key === "string" && typeof item.value === "string") merged.set(item.key, item.value);
  }
  for (const [key, value] of Object.entries(input.metadata)) merged.set(key, value);
  const metadataRes = await deps.request({
    url: `${base}/zones/${zone}/instances/${instanceName}/setMetadata`,
    method: "POST",
    body: { fingerprint: instance.metadata.fingerprint, items: [...merged].map(([key, value]) => ({ key, value })) },
  });
  await waitForOperation(zone, (metadataRes.data ?? {}) as ComputeOperation, `setMetadata ${instanceName}`);
}

export function createGatewayVmClient(deps: GatewayVmClientDeps): GatewayVmClient {
  const base = `https://compute.googleapis.com/compute/v1/projects/${deps.projectId}`;

  const waitForOperation = operationWaiter(deps, base);

  async function readInstance(instanceName: string, zone: string): Promise<ComputeInstance | null> {
    try {
      const res = await deps.request({ url: `${base}/zones/${zone}/instances/${instanceName}`, method: "GET" });
      return (res.data ?? {}) as ComputeInstance;
    } catch (err) {
      if (statusOf(err) === 404) return null;
      throw err;
    }
  }

  async function describe(instanceName: string, zone: string): Promise<GatewayVmDescription | null> {
    const instance = await readInstance(instanceName, zone);
    return instance ? describeInstance(instance, instanceName, zone) : null;
  }

  async function aggregatedList(filter: string): Promise<ComputeInstance[]> {
    const instances: ComputeInstance[] = [];
    let pageToken: string | undefined;
    do {
      const pageQuery = pageToken ? `&pageToken=${encodeURIComponent(pageToken)}` : "";
      const res = await deps.request({ url: `${base}/aggregated/instances?filter=${encodeURIComponent(filter)}${pageQuery}`, method: "GET" });
      const page = (res.data ?? {}) as ComputeAggregatedInstances;
      instances.push(...Object.values(page.items ?? {}).flatMap((scope) => scope.instances ?? []));
      pageToken = nonEmpty(page.nextPageToken) ?? undefined;
    } while (pageToken);
    return instances;
  }

  async function aggregatedFind(
    filter: string,
    keep: (instance: ComputeInstance) => boolean,
    ambiguity: (matches: ComputeInstance[]) => string,
  ): Promise<GatewayVmDescription | null> {
    const matches = (await aggregatedList(filter)).filter(keep);
    if (matches.length > 1) throw new Error(ambiguity(matches));
    return matches.length === 1 ? describeInstance(matches[0], matches[0].name ?? "unknown", zoneOf(matches[0], "")) : null;
  }

  function find(instanceName: string): Promise<GatewayVmDescription | null> {
    return aggregatedFind(`name = "${instanceName}"`, (instance) => instance.name === instanceName, (matches) => ambiguousByName(instanceName, matches));
  }

  function findByLabels(labels: Record<string, string>): Promise<GatewayVmDescription | null> {
    const filter = labelFilter(labels);
    return aggregatedFind(filter, carriesLabels(labels), (matches) => ambiguousByLabels(filter, matches));
  }

  async function list(input: ListGatewayVmsInput): Promise<GatewayVmDescription[]> {
    const instances = (await aggregatedList(labelFilter(input.labels))).filter(carriesLabels(input.labels));
    return instances.map((instance) => describeInstance(instance, instance.name ?? "unknown", zoneOf(instance, "")));
  }

  const bind = (instanceName: string, zone: string, input: BindGatewayVmInput): Promise<void> =>
    bindGatewayVmInstance({ deps, base, readInstance, waitForOperation }, instanceName, zone, input);

  async function insert(input: CreateGatewayVmInput, zone: string, provisioningModel: GatewayVmProvisioningModel, image: ComputeImageRef): Promise<"created" | "exists"> {
    let res: { status: number; data?: unknown };
    try {
      res = await deps.request({
        url: `${base}/zones/${zone}/instances`,
        method: "POST",
        body: instanceInsertBody(deps.projectId, input, zone, provisioningModel, image),
      });
    } catch (err) {
      if (statusOf(err) === 409) return "exists";
      throw err;
    }
    if (res.status === 409) return "exists";
    await waitForOperation(zone, (res.data ?? {}) as ComputeOperation, `insert ${input.instanceName}`);
    return "created";
  }

  async function create(input: CreateGatewayVmInput): Promise<CreateGatewayVmResult> {
    if (input.zones.length === 0) throw new Error(`${input.instanceName}: no zones to place it in`);
    const image = input.image
      ? await readImageRef(deps.request, input.image.name, input.imageProject ?? deps.projectId)
      : await readFamilyImage(deps.request, input.imageFamily, input.imageProject ?? deps.projectId);
    if (input.image && (image.name !== input.image.name || image.id !== input.image.id)) throw new Error("pinned VM image identity changed before creation");
    if (input.retainedHome && !image.homeAdmission) throw new Error("retained home requires the platform image's native migration and current-SSH admission contract");
    if (input.metadata[COMPUTER_HOME_RESTORE_METADATA_KEY] === "checkpoint" && !image.restoreGate) {
      throw new Error(`image ${image.name} does not gate the home's writers until a checkpoint restore admits them; refusing to create ${input.instanceName} for a checkpoint restore`);
    }
    const placement = await placeAcrossZones(input, (zone, model) => insert(input, zone, model, image), deps.log);
    const { outcome, zone, provisioningModel, fellBackToStandard } = placement;
    const description = await describe(input.instanceName, zone);
    if (!description) throw new Error(`insert ${input.instanceName}: instance vanished after ${outcome}`);
    if (outcome === "exists") {
      deps.log(`[gateway-vm] ${input.instanceName}: already exists in ${zone} (${description.status}); reusing`);
    }
    return {
      description,
      provisioningModel: description.provisioningModel ?? provisioningModel,
      fellBackToStandard,
      alreadyExisted: outcome === "exists",
    };
  }

  async function instanceAction(action: string, instanceName: string, zone: string, body?: unknown): Promise<void> {
    const res = await deps.request({ url: `${base}/zones/${zone}/instances/${instanceName}/${action}`, method: "POST", ...(body === undefined ? {} : { body }) });
    await waitForOperation(zone, (res.data ?? {}) as ComputeOperation, `${action} ${instanceName}`);
  }

  const lifecycle = (action: "stop" | "start" | "suspend" | "resume", instanceName: string, zone: string) => instanceAction(action, instanceName, zone);

  async function setServiceAccount(instanceName: string, zone: string, email: string): Promise<void> {
    await instanceAction("setServiceAccount", instanceName, zone, { email, scopes: [...GATEWAY_VM_ACCESS_SCOPES] });
  }

  async function setMachineType(instanceName: string, zone: string, machineType: string): Promise<void> {
    const action = () => instanceAction("setMachineType", instanceName, zone, { machineType: `zones/${zone}/machineTypes/${machineType}` });
    if (deps.journalMachineType) await deps.journalMachineType({ instanceName, zone, machineType }, action);
    else await action();
  }

  async function setProvisioningModel(instanceName: string, zone: string, provisioningModel: GatewayVmProvisioningModel): Promise<void> {
    const action = () => instanceAction("setScheduling", instanceName, zone, schedulingFor(provisioningModel));
    if (deps.journalProvisioningModel) await deps.journalProvisioningModel({ instanceName, zone, provisioningModel }, action);
    else await action();
  }

  async function start(instanceName: string, zone: string): Promise<StartGatewayVmResult> {
    try {
      await lifecycle("start", instanceName, zone);
      return { fellBackToStandard: false };
    } catch (err) {
      if (!await exhaustedSpot(err, "TERMINATED", () => describe(instanceName, zone))) throw err;
    }
    deps.log(`[gateway-vm] ${instanceName}: spot capacity exhausted in ${zone}; restarting on-demand`);
      await setProvisioningModel(instanceName, zone, "STANDARD");
    await lifecycle("start", instanceName, zone);
    return { fellBackToStandard: true };
  }

  async function resume(instanceName: string, zone: string): Promise<StartGatewayVmResult> {
    try {
      await lifecycle("resume", instanceName, zone);
      return { fellBackToStandard: false };
    } catch (err) {
      if (!await exhaustedSpot(err, "SUSPENDED", () => describe(instanceName, zone))) throw err;
    }
    deps.log(`[gateway-vm] ${instanceName}: spot capacity exhausted in ${zone} on resume; stopping and restarting`);
    await lifecycle("stop", instanceName, zone);
    return start(instanceName, zone);
  }

  async function remove(instanceName: string, zone: string): Promise<boolean> {
    let res: { status: number; data?: unknown };
    try {
      res = await deps.request({ url: `${base}/zones/${zone}/instances/${instanceName}`, method: "DELETE" });
    } catch (err) {
      if (statusOf(err) === 404) {
        deps.log(`[gateway-vm] ${instanceName}: already absent`);
        return false;
      }
      throw err;
    }
    await waitForOperation(zone, (res.data ?? {}) as ComputeOperation, `delete ${instanceName}`);
    return true;
  }


  const { listWarmStandby, createWarmStandby, claimWarmStandby } = createWarmStandbyVmClient({
    deps,
    base,
    aggregatedList,
    readInstance,
    describe,
    waitForOperation,
  });

  return {
    ...createVmHomeExtensions(deps, readInstance, waitForOperation),
    create,
    describe,
    find,
    findByLabels,
    list,
    bind,
    listWarmStandby,
    createWarmStandby,
    claimWarmStandby,
    updateGuestAgentImage: async (name, zone, update) => publishGuestAgentImage({
      request: deps.request, base, instance: await readInstance(name, zone), name, zone, update,
    }, waitForOperation),
    setServiceAccount,
    setMachineType,
    setProvisioningModel,
    stop: (instanceName, zone) => lifecycle("stop", instanceName, zone),
    start,
    suspend: (instanceName, zone) => lifecycle("suspend", instanceName, zone),
    resume,
    delete: remove, lastPreemptedAt: (instanceName, zone) => readLastPreemptedAt(deps.request, base, instanceName, zone),
    verifyBootReplacement: (window) => verifyBootReplacement(deps.request, base, window),
    readImage: (name, project = deps.projectId) => readImageRef(deps.request, name, project),
    readBootImage: (name, zone) => readBootImage(deps.request, base, name, zone), readFamilyImage: (family, project = deps.projectId) => readFamilyImage(deps.request, family, project),
  };
}

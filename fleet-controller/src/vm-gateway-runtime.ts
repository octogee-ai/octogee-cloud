import { sameGuestImageRef, type RetainedGuestDisks } from "@octogee/core/isolated-gateway-lifecycle";
import { isDeepStrictEqual } from "node:util";
import {
  type PlatformUserRecord,
  type FleetRegistryRecord,
  type PlatformStateStore,
} from "@octogee/core/platform-state";
import type { GatewayComputerProfile, GatewayVmProfile } from "@octogee/shared/types/sizing-profile";
import type { SizingTier } from "@octogee/shared/types/sizing";
import {
  isGatewayRuntime,
  isGatewayVmBootDiskType,
  isGatewayVmDesktop,
  resolveGatewayRuntime,
  type GatewayRuntime,
  type GatewayVmDesktop,
  type GatewayVmSpec,
  type GatewayVmState,
  type HelmInstancesMap,
  type RuntimeUserIdentity,
} from "@octogee/shared/types/glm";
import type { GatewayVmClient, GatewayVmDescription } from "./lib/compute-vm.js";
import { assertReplacementRecoveryCapacity, createVmLifecycle, PARKED_STATUSES, recordVmObservation, vmSpecDesktop } from "./vm-lifecycle.js";
import type { KubectlSubprocess } from "./fleet-ingress.js";
import {
  helmTemplateArgsFromUpgradeArgs,
  parseConcatenatedJson,
  renderVmRuntimeBundle,
  vmBuilderIdentityWithRebuildAllocation,
} from "./lib/vm-runtime-bundle.js";
import { buildUpgradeArgs, type HelmRunner, type HelmSubprocess } from "./helm-runner.js";

const VM_ROUTES_CONFIGMAP_KEY = "routes.json";

export interface ResumeGatewayVmOpts {
  gatewayId: string;
  imageRepository: string;
  imageTag: string;
  ownerUid?: string;
  deploymentIntentFingerprint?: string;
}

export interface VmGatewayRuntime extends HelmRunner {
  assertVmPauseNotPending(gatewayId: string, ownerUid?: string): void;
  pauseVm(gatewayId: string, ownerUid?: string): Promise<void>;
  resumeVm(opts: ResumeGatewayVmOpts): Promise<void>;
  prewarmBootImageId(gatewayId: string): Promise<string>;
  prewarmVmObservation(gatewayId: string, uid: string, requireGuestDisks?: boolean): Promise<ParkedPrewarmVmObservation | null>;
  updateGuestAgentImage(gatewayId: string, uid: string, instanceId: string, image: string): Promise<void>;
  readDeploymentPrerequisiteError(gatewayId: string): Promise<string | null>;
  recoverUnreachable(gatewayId: string): Promise<void>;
  deleteVm(ownerUid: string): Promise<boolean>;
  replaceStoppedVm(gatewayId: string, operationId: string, assertAuthority: () => Promise<void>, options?: { forceOwnerUid: string; expectedInstanceId: string }): Promise<Record<string, unknown>>;
  detectPreemption(gatewayId: string, sinceMs: number): Promise<string | null>;
}

export interface ParkedPrewarmVmObservation {
  instanceId: string;
  status: string;
  bootImageId: string;
  recoveryReady: boolean;
  guestDisks?: RetainedGuestDisks;
}

export interface VmGatewayRuntimeDeps {
  store: PlatformStateStore;
  namespace: string;
  environment: string;
  runHelm: HelmSubprocess;
  runKubectl: KubectlSubprocess;
  vm: GatewayVmClient;
  vmSpec: GatewayVmSpec;
  computeProjectId: string;
  bridgeServiceName: string;
  hostAliasNames: readonly string[];
  kubernetes: { apiHost: string; apiPort: string; caCert: string };
  routesConfigMap: string;
  ensureAuthSecret?: (opts: { namespace: string; gatewayId: string }) => Promise<void>;
  readDesiredStatus: (gatewayId: string) => Promise<string | null>;
  journalBootUpgrade: (input: { gatewayId: string; ownerUid: string; instanceId: string; imageId: string }, work: (assertAuthority: () => Promise<void>) => Promise<void>) => Promise<void>;
  upgradeTimeout?: string;
  wait: (ms: number) => Promise<void>;
  disposableParking?: boolean;
  homeCheckpointTimeoutMs?: number;
  homeCheckpointPollMs?: number;
  onVmRuntimeSettled: (gatewayId: string) => void;
  onVmDeploymentPublished: (gatewayId: string) => void;
  now: () => number;
  log: (msg: string) => void;
}

export async function findGatewayVmPolicy(
  store: Pick<PlatformStateStore, "config">,
  tier: SizingTier,
  runtime?: GatewayRuntime,
): Promise<GatewayComputerProfile | null> {
  const config = await store.config.orchestrator.get();
  const matches = Object.entries(config?.sizingProfiles ?? {}).flatMap(([key, entry]) =>
    entry.isolation === "isolated" && entry.sizingTier === tier && (runtime === undefined || entry.computer.runtime === runtime)
      ? [{ key, policy: entry.computer }]
      : []);
  const [first] = matches;
  if (!first) return null;
  if (matches.some(({ policy }) => !isDeepStrictEqual(policy, first.policy))) {
    throw new Error(`Conflicting gateway VM policies for sizing tier ${tier}: ${matches.map(({ key }) => key).join(", ")}`);
  }
  return first.policy;
}

export async function resolveGatewayVmPolicy(
  store: Pick<PlatformStateStore, "config">,
  sizingTier: SizingTier | null | undefined,
): Promise<GatewayComputerProfile> {
  const tier = sizingTier ?? "s";
  const policy = await findGatewayVmPolicy(store, tier);
  if (!policy) throw new Error(`No gateway VM policy for sizing tier ${tier}`);
  return policy;
}

export async function findSizingProfileComputer(
  store: Pick<PlatformStateStore, "config">,
  sizingProfile: string,
): Promise<GatewayComputerProfile | null> {
  const profiles = (await store.config.orchestrator.get())?.sizingProfiles ?? {};
  const profile = Object.hasOwn(profiles, sizingProfile) ? profiles[sizingProfile] : undefined;
  return profile?.isolation === "isolated" ? profile.computer : null;
}

async function sizingProfileComputer(
  store: Pick<PlatformStateStore, "config">,
  gatewayId: string,
  sizingProfile: string,
): Promise<GatewayComputerProfile> {
  const computer = await findSizingProfileComputer(store, sizingProfile);
  if (!computer) throw new Error(`gateway ${gatewayId}: sizing profile ${sizingProfile} is not an isolated sizing profile`);
  return computer;
}


export function resolveIsolatedParking(env: Record<string, string | undefined>): boolean {
  const raw = env.GATEWAY_BUILDER_DISPOSABLE_PARKING?.trim();
  if (!raw || raw === "false") return false;
  if (raw === "true") throw new Error("disposable-home parking was withdrawn; user home disks must be retained");
  throw new Error(`GATEWAY_BUILDER_DISPOSABLE_PARKING must be true or false (got ${raw})`);
}

function assertZones(zones: unknown): void {
  if (!Array.isArray(zones) || zones.length === 0 || zones.some((zone) => typeof zone !== "string" || zone.length === 0)) {
    throw new Error("GATEWAY_VM_SPEC_JSON.zones must be a non-empty array of zone names");
  }
  if (new Set(zones).size !== zones.length) throw new Error("GATEWAY_VM_SPEC_JSON.zones must not repeat a zone");
}

export function parseGatewayVmSpec(raw: string | undefined): GatewayVmSpec {
  if (!raw?.trim()) throw new Error("GATEWAY_VM_SPEC_JSON is required for GCE gateway VMs");
  const spec = JSON.parse(raw) as Partial<GatewayVmSpec>;
  const strings = ["machineType", "imageFamily", "serviceAccountEmail", "subnetwork"] as const;
  for (const key of strings) {
    if (typeof spec[key] !== "string" || spec[key].length === 0) throw new Error(`GATEWAY_VM_SPEC_JSON.${key} must be a non-empty string`);
  }
  if (spec.imageProject !== undefined && (typeof spec.imageProject !== "string" || spec.imageProject.length === 0)) {
    throw new Error("GATEWAY_VM_SPEC_JSON.imageProject must be a non-empty string when set");
  }
  if (typeof spec.diskSizeGb !== "number" || spec.diskSizeGb <= 0) throw new Error("GATEWAY_VM_SPEC_JSON.diskSizeGb must be a positive number");
  if (typeof spec.homeDiskSizeGb !== "number" || spec.homeDiskSizeGb <= 0) throw new Error("GATEWAY_VM_SPEC_JSON.homeDiskSizeGb must be a positive number");
  assertSpecChoices(spec);
  assertZones(spec.zones);
  return spec as GatewayVmSpec;
}

function assertSpecChoices(spec: Partial<GatewayVmSpec>): void {
  if (spec.provisioningModel !== "SPOT" && spec.provisioningModel !== "STANDARD") {
    throw new Error("GATEWAY_VM_SPEC_JSON.provisioningModel must be SPOT or STANDARD");
  }
  if (!isGatewayVmDesktop(spec.desktop)) throw new Error("GATEWAY_VM_SPEC_JSON.desktop must be omarchy or x11");
  if (!isGatewayVmBootDiskType(spec.bootDiskType)) throw new Error("GATEWAY_VM_SPEC_JSON.bootDiskType must be pd-ssd or pd-balanced");
}

type TierVmShape = Pick<GatewayVmSpec, "machineType" | "diskSizeGb" | "bootDiskType" | "homeDiskSizeGb" | "provisioningModel" | "desktop">;

function tierVmShape(policy: GatewayVmProfile): TierVmShape {
  if (!policy.machineType || !policy.provisioningModel || !policy.bootDisk) throw new Error("a gce-vm user tier needs a machine type, provisioning model and boot disk");
  return {
    machineType: policy.machineType, diskSizeGb: policy.bootDisk.sizeGb, bootDiskType: policy.bootDisk.type,
    homeDiskSizeGb: policy.homeSizeGiB, provisioningModel: policy.provisioningModel, desktop: policy.desktop,
  };
}

function runtimeRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function hasObservedClusterPods(data: Partial<FleetRegistryRecord>): boolean {
  const observation = runtimeRecord(data.kubernetes);
  return ["ready", "not-ready"].includes(String(observation.status))
    && typeof observation.totalPods === "number" && observation.totalPods > 0;
}

function hasPriorClusterDeployment(data: Partial<FleetRegistryRecord>, gatewayId: string): boolean {
  const helm = runtimeRecord(data.helm);
  return helm.releaseName === `octogee-gw-${gatewayId}`
    && helm.deploymentName === `octogee-gateway-${gatewayId}`
    && typeof helm.lastAppliedAt === "number" && Number.isFinite(helm.lastAppliedAt) && helm.lastAppliedAt > 0;
}

function validateRuntimeObservation(data: Partial<FleetRegistryRecord>, gatewayId: string): void {
  if (data.runtime !== undefined && !isGatewayRuntime(data.runtime)) {
    throw new Error(`gateway ${gatewayId}: invalid runtime stamp ${String(data.runtime)}`);
  }
  const hasVm = data.vm != null || data.vmInstance != null;
  if (hasVm && data.runtime === undefined) throw new Error(`gateway ${gatewayId}: unstamped VM state requires operator reconciliation`);
  if ((hasVm && data.runtime === "cluster") || (data.runtime === "gce-vm" && hasObservedClusterPods(data))) {
    throw new Error(`gateway ${gatewayId}: conflicting cluster and VM runtime observations`);
  }
}

interface GatewayRuntimeStampInput {
  store: Pick<PlatformStateStore, "config" | "fleetRegistry" | "transaction">;
  gatewayId: string;
  initial: FleetRegistryRecord;
  gatewayClass: string | null | undefined;
  sizingTier?: SizingTier | null;
  sizingProfile?: string | null;
  ephemeralHomeGiB?: number;
  vmSpec: GatewayVmSpec | null;
  assertStorage?: (runtime: GatewayRuntime) => Promise<void>;
  log: (msg: string) => void;
}

async function reconcileStampedVmSpec(input: GatewayRuntimeStampInput, data: Partial<FleetRegistryRecord>): Promise<void> {
  if (data.runtime !== "gce-vm" || input.gatewayClass !== "isolated" || !input.vmSpec) return;
  const tier = input.sizingTier ?? "s";
  const named = input.sizingProfile ? await findSizingProfileComputer(input.store, input.sizingProfile) : null;
  if (input.sizingProfile && !named) {
    if (!data.vmSpec) throw new Error(`gateway ${input.gatewayId}: sizing profile ${input.sizingProfile} is not an isolated sizing profile`);
    input.log(`[vm-gateway-runtime] ${input.gatewayId}: sizing profile ${input.sizingProfile} is not an isolated sizing profile; keeping the stamped VM spec`);
    return;
  }
  const policy = named ?? await findGatewayVmPolicy(input.store, tier, "gce-vm");
  if (!policy) {
    if (!data.vmSpec) throw new Error(`No gateway VM policy for sizing tier ${tier}`);
    input.log(`[vm-gateway-runtime] ${input.gatewayId}: no sizing profile has tier ${tier}; keeping the stamped VM spec`);
    return;
  }
  if (policy.runtime !== "gce-vm") return;
  const shape = tierVmShape(policy);
  await input.store.transaction({ label: "gateway-runtime.reconcile-vm-spec" }, async (transaction) => {
    const current = await transaction.fleetRegistry.get(input.gatewayId);
    if (current?.runtime !== "gce-vm") throw new Error(`gateway ${input.gatewayId}: runtime changed during VM specification reconciliation`);
    const prior = runtimeRecord(current.vmSpec);
    if ((Object.keys(shape) as Array<keyof TierVmShape>).every((key) => prior[key] === shape[key])) return;
    await transaction.fleetRegistry.patch(input.gatewayId, {
      vmSpec: { ...input.vmSpec, ...prior, ...shape } as GatewayVmSpec,
    }, { revision: current.revision });
  });
}

async function newGatewayVmPolicy(
  input: GatewayRuntimeStampInput,
  data: Partial<FleetRegistryRecord>,
): Promise<GatewayVmProfile | null> {
  if (input.gatewayClass !== "isolated" || hasObservedClusterPods(data) || hasPriorClusterDeployment(data, input.gatewayId)) return null;
  const policy = input.sizingProfile
    ? await sizingProfileComputer(input.store, input.gatewayId, input.sizingProfile)
    : await resolveGatewayVmPolicy(input.store, input.sizingTier);
  return policy.runtime === "gce-vm" ? policy : null;
}

export async function stampGatewayRuntime(input: GatewayRuntimeStampInput): Promise<GatewayRuntime> {
  if (input.initial.gatewayId !== input.gatewayId) throw new Error(`gateway ${input.gatewayId}: initial runtime record names ${input.initial.gatewayId}`);
  const data: Partial<FleetRegistryRecord> = (await input.store.fleetRegistry.get(input.gatewayId)) ?? {};
  validateRuntimeObservation(data, input.gatewayId);
  if (input.ephemeralHomeGiB !== undefined && (input.gatewayClass !== "isolated" || data.runtime === "gce-vm")) {
    throw new Error(`gateway ${input.gatewayId}: ephemeral home requires an isolated cluster runtime`);
  }
  if (isGatewayRuntime(data.runtime)) {
    await input.assertStorage?.(data.runtime);
    await reconcileStampedVmSpec(input, data);
    return data.runtime;
  }
  const policy = input.ephemeralHomeGiB === undefined ? await newGatewayVmPolicy(input, data) : null;
  const runtime: GatewayRuntime = policy?.runtime ?? "cluster";
  if (policy && !input.vmSpec) throw new Error(`gateway ${input.gatewayId}: gce-vm runtime needs a vmSpec`);
  await input.assertStorage?.(runtime);
  await input.store.fleetRegistry.upsert(input.gatewayId, input.initial, {
    runtime, ...(policy ? { vmSpec: { ...input.vmSpec!, ...tierVmShape(policy) } } : {}),
  });
  input.log(`[vm-gateway-runtime] ${input.gatewayId}: runtime stamped ${runtime}`);
  return runtime;
}

type VmInstanceRecord = HelmInstancesMap[string] & Partial<RuntimeUserIdentity>;

function withoutUndefined<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

export function vmRoutesFromRecords(records: readonly FleetRegistryRecord[]): Record<string, string> {
  const routes: Record<string, string> = {};
  for (const record of records) {
    if (resolveGatewayRuntime(record.runtime) !== "gce-vm") continue;
    const vm: Partial<GatewayVmState> | null | undefined = record.vm;
    if (vm && typeof vm.internalIp === "string" && vm.internalIp.length > 0 && vm.status === "RUNNING") {
      routes[record.gatewayId] = vm.internalIp;
    }
  }
  return routes;
}

function homeStorageIdOf(uid: string, user: PlatformUserRecord | null): string | undefined {
  const disk = user?.home.homeStorage?.disk as { id?: unknown } | undefined;
  if (disk?.id === undefined) return undefined;
  if (typeof disk.id !== "string" || disk.id.length === 0) throw new Error(`User ${uid}: home storage disk id is malformed`);
  return disk.id;
}

function vmDeploymentBecameRoutable(previous: FleetRegistryRecord | null, vm: GatewayVmState | undefined): boolean {
  if (vm?.status !== "RUNNING" || !vm.internalIp) return false;
  return previous?.vmInstance?.replicas !== 1 || previous.vm?.status !== "RUNNING" ||
    previous.vm.instanceId !== vm.instanceId || previous.vm.startedAt !== vm.startedAt;
}

function observedVmDeployment(record: FleetRegistryRecord | null): HelmInstancesMap[string] | null {
  const instance = record?.vmInstance as HelmInstancesMap[string] | undefined;
  if (!instance) return null;
  if (PARKED_STATUSES.has(record?.vm?.status ?? "")) {
    return { ...instance, replicas: 0 };
  }
  return instance;
}

async function resumePinnedVmInstance(
  deps: Pick<VmGatewayRuntimeDeps, "store" | "onVmDeploymentPublished">,
  vmLifecycle: ReturnType<typeof createVmLifecycle>,
  helpers: { bridgeIp: () => Promise<string>; reconcileRoutes: () => Promise<void> },
  opts: ResumeGatewayVmOpts,
): Promise<void> {
  const { gatewayId, imageRepository, imageTag, ownerUid, deploymentIntentFingerprint } = opts;
  vmLifecycle.assertVmPauseNotPending(gatewayId, ownerUid);
  const [previousRuntime, bridge, existingBundle] = await Promise.all([
    deps.store.fleetRegistry.get(gatewayId),
    helpers.bridgeIp(),
    deps.store.gateways.vmRuntime.get(gatewayId),
  ]);
  const expectedImage = `${imageRepository}:${imageTag}`;
  const bundleGateway = existingBundle?.containers.find((container) => container.name === "gateway");
  const aliasesMatchBridge = existingBundle !== null &&
    Object.values(existingBundle.hostAliases).every((ip) => ip === bridge);
  if (!existingBundle || existingBundle.gatewayId !== gatewayId || !bundleGateway ||
      !sameGuestImageRef(bundleGateway.image, expectedImage) || !aliasesMatchBridge) {
    throw new Error(`gateway ${gatewayId}: cannot resume VM without a matching installed runtime bundle`);
  }
  const activeVm = await vmLifecycle.ensureVm(gatewayId, expectedImage, ownerUid, bridge);
  await helpers.reconcileRoutes();
  await deps.store.transaction({ label: "vm-gateway-runtime.resume-instance" }, async (tx) => {
    const current = await tx.fleetRegistry.get(gatewayId);
    if (!current?.vmInstance) return;
    await tx.fleetRegistry.patch(gatewayId, {
      vmInstance: withoutUndefined({
        ...current.vmInstance,
        replicas: 1,
        ...(deploymentIntentFingerprint ? { deploymentIntentFingerprint } : {}),
      }),
    }, { revision: current.revision });
  });
  if (vmDeploymentBecameRoutable(previousRuntime, activeVm)) deps.onVmDeploymentPublished(gatewayId);
}

function createRouteReconciler(
  deps: Pick<VmGatewayRuntimeDeps, "namespace" | "log" | "store" | "routesConfigMap">,
  kubectl: (args: string[], opts?: Parameters<KubectlSubprocess>[1]) => Promise<string>,
): () => Promise<void> {
  let routesTail: Promise<void> = Promise.resolve();
  let refreshedRoutesVersion: string | undefined;

  function reconcileRoutes(): Promise<void> {
    const pending = routesTail.then(publishRoutes);
    routesTail = pending.catch(() => undefined);
    return pending;
  }

  async function publishRoutes(): Promise<void> {
    const routes = vmRoutesFromRecords(await deps.store.fleetRegistry.list({ runtime: "gce-vm" }));
    const manifest = JSON.stringify({
      apiVersion: "v1",
      kind: "ConfigMap",
      metadata: {
        name: deps.routesConfigMap,
        namespace: deps.namespace,
        labels: { "app.kubernetes.io/managed-by": "glm-controller", "octogee.ai/controller": "cowboy" },
      },
      data: { [VM_ROUTES_CONFIGMAP_KEY]: JSON.stringify(routes) },
    });
    const version = (await kubectl([
      "apply", "-n", deps.namespace, "-f", "-", "-o", "jsonpath={.metadata.resourceVersion}",
    ], { stdin: `${manifest}\n` })).trim();
    deps.log(`[vm-gateway-runtime] routes reconciled: ${Object.keys(routes).length} VM gateway(s)`);
    if (!version || version === refreshedRoutesVersion) return;

    // A pod metadata update prompts kubelet to refresh its projected routes.
    // Keep the deadline on the subprocess. An explicit kubectl request timeout
    // made API discovery return NotFound in the TEST controller. The mounted
    // ConfigMap still propagates normally if this best-effort refresh fails.
    try {
      await kubectl([
        "annotate", "pods", "-n", deps.namespace, "-l", "octogee.ai/vm-route-consumer=true",
        `octogee.ai/vm-routes-version=${version}`, "--overwrite",
      ], { timeoutMs: 5_000 });
      refreshedRoutesVersion = version;
    } catch (error) {
      deps.log(`[vm-gateway-runtime] route consumer refresh failed for version ${version}: ${String(error)}`);
    }
  }

  return reconcileRoutes;
}

export function createVmGatewayRuntime(deps: VmGatewayRuntimeDeps): VmGatewayRuntime {
  const upgradeTimeout = deps.upgradeTimeout ?? "10m";
  const reconcileRoutes = createRouteReconciler(deps, kubectl);

  async function kubectl(args: string[], opts?: Parameters<KubectlSubprocess>[1]): Promise<string> {
    const result = await deps.runKubectl(args, opts);
    if (result.code !== 0) {
      throw new Error(`kubectl ${args.slice(0, 3).join(" ")} failed (code=${result.code}): ${result.stderr.trim() || result.stdout.trim()}`);
    }
    return result.stdout;
  }

  async function readSecret(name: string, key: string): Promise<string> {
    const { data } = JSON.parse(await kubectl(["get", "secret", name, "-n", deps.namespace, "-o", "json"])) as { data?: Record<string, unknown> };
    const raw = data && Object.hasOwn(data, key) ? data[key] : undefined;
    if (typeof raw !== "string" || raw.length === 0) throw new Error(`secret ${name}/${key} in ${deps.namespace} is empty or missing`);
    return Buffer.from(raw, "base64").toString("utf8");
  }

  async function bridgeIp(): Promise<string> {
    const ip = (await kubectl(["get", "svc", deps.bridgeServiceName, "-n", deps.namespace, "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}"])).trim();
    if (!ip) throw new Error(`service ${deps.bridgeServiceName} in ${deps.namespace} has no internal load balancer IP yet`);
    return ip;
  }

  async function renderManifests(opts: Parameters<HelmRunner["upsertInstance"]>[0], desktop: GatewayVmDesktop): Promise<unknown[]> {
    const release = `octogee-gw-${opts.revisionId ?? opts.gatewayId}`;
    const args = [...helmTemplateArgsFromUpgradeArgs(buildUpgradeArgs({ ...opts, release, upgradeTimeout })), "--set", `computerDesktop=${desktop}`, "--set", "runtimeKind=gce-vm"];
    const rendered = await deps.runHelm(args);
    if (rendered.code !== 0) {
      throw new Error(`helm template ${release} failed (code=${rendered.code}): ${rendered.stderr.trim() || rendered.stdout.trim()}`);
    }
    return parseConcatenatedJson(await kubectl(["create", "--dry-run=client", "-o", "json", "-f", "-"], { stdin: rendered.stdout }));
  }

  const vmLifecycle = createVmLifecycle({
    computeProjectId: deps.computeProjectId,
    store: deps.store,
    vm: deps.vm,
    environment: deps.environment,
    vmSpec: deps.vmSpec,
    readDesiredStatus: deps.readDesiredStatus,
    journalBootUpgrade: deps.journalBootUpgrade,
    resolveBridge: bridgeIp,
    reconcileRoutes,
    wait: deps.wait,
    disposableParking: deps.disposableParking,
    homeCheckpointTimeoutMs: deps.homeCheckpointTimeoutMs,
    homeCheckpointPollMs: deps.homeCheckpointPollMs,
    onVmRuntimeSettled: deps.onVmRuntimeSettled,
    now: deps.now,
    log: deps.log,
  });

  return {
    async readDeployedInstances() {
      const entries: Array<[string, HelmInstancesMap[string]]> = [];
      for (const record of await deps.store.fleetRegistry.list({ runtime: "gce-vm" })) {
        const instance = observedVmDeployment(record);
        if (instance) entries.push([record.gatewayId, instance]);
      }
      return Object.fromEntries(entries);
    },

    async readDeployedInstance({ gatewayId }) {
      return observedVmDeployment(await deps.store.fleetRegistry.get(gatewayId));
    },

    async pauseVm(gatewayId, ownerUid) {
      await vmLifecycle.pauseVm(gatewayId, true, ownerUid);
    },

    async resumeVm(opts) {
      await resumePinnedVmInstance(deps, vmLifecycle, { bridgeIp, reconcileRoutes }, opts);
    },

    async upsertInstance(opts) {
      const { gatewayId } = opts;
      vmLifecycle.assertVmPauseNotPending(gatewayId, opts.builderIdentity?.ownerUid);
      if (deps.ensureAuthSecret) await deps.ensureAuthSecret({ namespace: deps.namespace, gatewayId });
      const previousRuntime = await deps.store.fleetRegistry.get(gatewayId);
      const desktop = vmSpecDesktop(previousRuntime?.vmSpec, deps.vmSpec);
      const [manifests, bridge, previous] = await Promise.all([
        renderManifests(opts, desktop), bridgeIp(), deps.store.gateways.vmRuntime.get(gatewayId),
      ]);
      const builderIdentity = await vmBuilderIdentityWithRebuildAllocation({
        runtime: previousRuntime, previous, identity: opts.builderIdentity, readRoot: () => deps.store.gateways.roots.get(gatewayId),
      });
      const ownerUid = builderIdentity?.ownerUid;
      const homeStorageId = ownerUid ? homeStorageIdOf(ownerUid, await deps.store.users.records.get(ownerUid)) : undefined;
      const bundle = await renderVmRuntimeBundle({
        previous,
        ...(homeStorageId ? { homeStorageId } : {}),
        ...(builderIdentity ? { builderIdentity } : {}),
        gatewayId,
        namespace: deps.namespace,
        imageRepository: opts.imageRepository,
        imageTag: opts.imageTag,
        desktop,
        computer: { serviceAccountEmail: deps.vmSpec.serviceAccountEmail, projectId: deps.computeProjectId },
        manifests,
        readSecret,
        hostAliases: Object.fromEntries(deps.hostAliasNames.map((name) => [name, bridge])),
        kubernetes: deps.kubernetes,
        now: deps.now,
      });
      const instance: VmInstanceRecord = withoutUndefined({
        enabled: true,
        image: { repository: opts.imageRepository, tag: opts.imageTag },
        gatewayId,
        chartFingerprint: opts.chartFingerprint,
        deploymentIntentFingerprint: opts.deploymentIntentFingerprint,
        serviceAccountName: opts.serviceAccountName,
        serviceAccount: opts.serviceAccount,
        gatewayContainerSecurityContext: opts.gatewayContainerSecurityContext,
        builderAccess: opts.builderAccess,
        profile: opts.profile,
        gatewayClass: opts.gatewayClass,
        imageProfile: opts.imageProfile,
        ownerUid,
        builderSlug: opts.builderIdentity?.builderSlug,
        sizingTier: opts.sizingTier,
        replicas: opts.replicas,
      });
      let activeVm: GatewayVmState | undefined;
      if (opts.replicas === 0) {
        if (!await vmLifecycle.pauseVm(gatewayId, opts.deferVmPause, ownerUid)) return;
      } else {
        activeVm = await vmLifecycle.ensureVm(gatewayId, `${opts.imageRepository}:${opts.imageTag}`, ownerUid, bridge);
      }
      if (ownerUid && bundle.volumes.some(volume => volume.name === "project-materializations" && volume.kind === "ephemeral")) {
        await deps.store.users.records.patch(ownerUid, { home: { projectStorageNativeBoot: true } });
      }
      await deps.store.gateways.vmRuntime.put(gatewayId, bundle);
      deps.log(`[vm-gateway-runtime] ${gatewayId}: runtime bundle ${bundle.version} rendered (${opts.imageTag})`);
      await reconcileRoutes();
      await deps.store.fleetRegistry.patch(gatewayId, { vmInstance: { ...instance } });
      if (opts.replicas === 1 && vmDeploymentBecameRoutable(previousRuntime, activeVm)) deps.onVmDeploymentPublished(gatewayId);
    },

    async removeInstance({ gatewayId, awaitHomeCheckpoint }) {
      const parked = await vmLifecycle.parkVm(gatewayId, { awaitHomeCheckpoint: awaitHomeCheckpoint === true });
      await deps.store.gateways.vmRuntime.delete(gatewayId);
      await recordVmObservation(deps, gatewayId, { vm: parked, vmInstance: { clear: true } }, "park");
      await reconcileRoutes();
    },

    async listPendingReleases() {
      return [];
    },

    async recoverRelease({ gatewayId }) {
      return `${gatewayId}: VM runtime has no Helm release to recover`;
    },

    async prewarmBootImageId(gatewayId) {
      const runtime = await deps.store.fleetRegistry.get(gatewayId);
      const spec = runtime?.vmSpec ?? deps.vmSpec;
      return (await deps.vm.readFamilyImage(spec.imageFamily, spec.imageProject)).id;
    },
    async prewarmVmObservation(gatewayId, uid, requireGuestDisks = false) {
      const runtime = await deps.store.fleetRegistry.get(gatewayId);
      const vm = runtime?.vm;
      if (!vm?.instanceId) return null;
      const observed = await deps.vm.describe(vm.instanceName, vm.zone);
      if (!isOwnedVm(observed, vm.instanceId, gatewayId, uid)) return null;
      if (!["RUNNING", "SUSPENDED"].includes(observed.status)) return null;
      const guestDisks = requireGuestDisks ? await deps.vm.readAttachedGuestDisks(vm.instanceName, vm.zone, uid, vm.instanceId) : undefined;
      const bootImageId = guestDisks?.bootImageId ?? (await deps.vm.readBootImage(vm.instanceName, vm.zone)).id;
      const checked = await deps.vm.describe(vm.instanceName, vm.zone);
      if (!isOwnedVm(checked, vm.instanceId, gatewayId, uid) || checked.status !== observed.status) return null;
      let recoveryReady = true;
      try {
        assertReplacementRecoveryCapacity(runtime ?? undefined, vm, checked);
      } catch {
        recoveryReady = false;
      }
      return { instanceId: vm.instanceId, status: observed.status, bootImageId, recoveryReady, ...(guestDisks ? { guestDisks } : {}) };
    },
    async updateGuestAgentImage(gatewayId, uid, instanceId, image) {
      const runtime = await deps.store.fleetRegistry.get(gatewayId);
      const vm = runtime?.vm;
      if (!vm || vm.instanceId !== instanceId) throw new Error("Verified guest VM changed before publishing the agent image");
      await deps.vm.updateGuestAgentImage(vm.instanceName, vm.zone, { instanceId, gatewayId, ownerUid: uid, image });
    },
    readDeploymentPrerequisiteError: vmLifecycle.readDeploymentPrerequisiteError,
    recoverUnreachable: vmLifecycle.recoverUnreachable,
    deleteVm: vmLifecycle.deleteVm,
    assertVmPauseNotPending: vmLifecycle.assertVmPauseNotPending,
    replaceStoppedVm: vmLifecycle.replaceStoppedVm,
    detectPreemption: vmLifecycle.detectPreemption,
  };
}

function isOwnedVm(observed: GatewayVmDescription | null, instanceId: string, gatewayId: string, uid: string): observed is GatewayVmDescription {
  return observed !== null && observed.instanceId === instanceId && observed.gatewayId === gatewayId &&
    observed.metadata["octogee-owner-uid"] === uid;
}

export function createRuntimeDispatchingHelmRunner(input: {
  cluster: HelmRunner;
  vm: HelmRunner;
  isVmGateway: (gatewayId: string) => Promise<boolean>;
}): HelmRunner {
  const pick = async (gatewayId: string) => ((await input.isVmGateway(gatewayId)) ? input.vm : input.cluster);
  async function assertObservedRuntime(gatewayId: string, hasCluster: boolean, hasVm: boolean): Promise<void> {
    const vmStamped = await input.isVmGateway(gatewayId);
    if ((hasCluster && hasVm) || (vmStamped && hasCluster) || (!vmStamped && hasVm)) {
      throw new Error(`gateway ${gatewayId}: conflicting cluster and VM deployments or runtime stamp`);
    }
  }
  return {
    async readSharedInstallation(opts) {
      const [cluster, vm] = await Promise.all([input.cluster.readSharedInstallation?.(opts), input.vm.readDeployedInstance(opts)]);
      await assertObservedRuntime(opts.gatewayId, Boolean(cluster), Boolean(vm));
      return cluster ?? null;
    },
    matchesDeployedManifest: input.cluster.matchesDeployedManifest?.bind(input.cluster),
    async readDeployedInstances(opts) {
      const [cluster, vm] = await Promise.all([input.cluster.readDeployedInstances(opts), input.vm.readDeployedInstances(opts)]);
      await Promise.all([...new Set([...Object.keys(cluster), ...Object.keys(vm)])]
        .map((gatewayId) => assertObservedRuntime(gatewayId, Boolean(cluster[gatewayId]), Boolean(vm[gatewayId]))));
      return { ...cluster, ...vm };
    },
    async readDeployedInstance(opts) {
      const [cluster, vm] = await Promise.all([input.cluster.readDeployedInstance(opts), input.vm.readDeployedInstance(opts)]);
      await assertObservedRuntime(opts.gatewayId, Boolean(cluster), Boolean(vm));
      return cluster ?? vm;
    },
    async upsertInstance(opts) {
      return (await pick(opts.gatewayId)).upsertInstance(opts);
    },
    async removeInstance(opts) {
      return (await pick(opts.gatewayId)).removeInstance(opts);
    },
    listPendingReleases: (opts) => input.cluster.listPendingReleases(opts),
    async recoverRelease(opts) {
      return (await pick(opts.gatewayId)).recoverRelease(opts);
    },
  };
}

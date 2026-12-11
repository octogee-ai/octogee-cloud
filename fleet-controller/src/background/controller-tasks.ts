import type { SharedHeldReturnMaintenanceAdmin } from "@octogee/core/fleet-state";
import type { UserAccounts, UserSignInHosts } from "@octogee/core/admin-user-router";
import type { AdminUserDirectorySource, AdminUserProductDetail, AdminUserSpendDeps } from "@octogee/core/admin-user-directory-router";
import { provisionGatewayAuthSecret } from "@octogee/core/secret-store";
import { listGatewayBuilds } from "@octogee/core/artifact-registry";
import type { deploymentSettingsForRuntime } from "@octogee/core/deployment-environment";
import { revokeAllConnectorGrantsForUser } from "@octogee/core/connector-revocation";
import { createGiteaGitHost, type GitKeyHolders, type GitKeySweepMode } from "@octogee/core/git-host";
import type { GatewayArtifact } from "@octogee/core/gateway-live-release";
import type { IdentityProvider } from "@octogee/core/identity-provider";
import type { createMigrationClient } from "@octogee/core/fleet-migration-client";
import { createPlacementAutomationGate } from "@octogee/core/placement-automation-handoff";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import type { strandedSourceGatewayCalls } from "@octogee/core/stranded-source-restore";
import type { UserAccountReader } from "@octogee/core/user-account";
import { CONNECTOR_OAUTH_REVOCATION_TARGETS } from "@octogee/shared/types/connectors";
import type { AdminUserHome, HomeServiceJournal } from "../admin-isolated-capabilities.js";
import { createDurableRebuildPreflightVerifier } from "../durable-rebuild-preflight.js";
import type { AuthSecretEnsurer } from "../auth-secret-ensurer.js";
import { createCloudLoggingSource } from "../cloud-logging-source.js";
import { createConnectorSecretDecryptor } from "../connector-secret-decryption.js";
import { createFleetInformer, type FleetInformer } from "../fleet-informer.js";
import { spawnKubectl } from "../fleet-ingress.js";
import { createBuilderOwnerProductReview } from "../middleware/builder-owner-rebuild-auth.js";
import type { ObserveEphemeralNodeExclusion } from "../gateway-kubernetes-observation.js";
import { startGatewayHeartbeatPoller, type GatewayHeartbeatPollerDeps } from "../gateway-heartbeat-poller.js";
import { parseGiteaGatewayKeyGcMode, readFleetLiveKeyHolders, readLiveKeyHoldersReleasingDead, startGiteaGatewayKeyGc } from "../gitea-gateway-key-gc.js";
import { startHelmRecoverySweeper } from "../helm-recovery-sweeper.js";
import type { HelmRunner } from "../helm-runner.js";
import type { AgentStoreCellAllocationConfig } from "@octogee/core/agent-store-cells";
import { startHttpServer, type HttpLeaderStatus, type HttpServerDeps, type ProductAdminRoutes } from "../http-server.js";
import type { FleetK8sInformerCache, K8sApiClient } from "../k8s-api-client.js";
import { ISOLATED_POD_BLOCKER_OBSERVE_MS, readIsolatedPodBlocker, startIsolatedPodBlockerObserver } from "../isolated-pod-home.js";
import type { createGatewayVmClient } from "../lib/compute-vm.js";
import { runGatewayRuntimeExclusive } from "../lib/gateway-runtime-mutation.js";
import type { KubeOps } from "../lib/kube-ops.js";
import type { Logger } from "../lib/logger.js";
import type { ProductContext } from "../lib/user-ops/user-lifecycle-product.js";
import { startNativeReturnHoldReaper } from "../native-return-hold-reaper.js";
import { STALLED_OPERATION_OBSERVE_MS, startStalledOperationObserver } from "../operation-stall.js";
import { startPlacement, type PlacementProductDeps, type PlacementProductFactory } from "../placement-product.js";
import type { ProvisioningServiceRuntime } from "../provisioning-service-runtime.js";
import { startSchedulerHandoffRelease } from "../scheduler-handoff-release.js";
import type { installedSharedReleaseReader } from "../shared-release-selection.js";
import { createStrandedSourceRetry } from "../stranded-source-retry.js";
import { startStuckOpReaper } from "../stuck-op-reaper.js";
import type { controllerSizingReaders } from "../user-documents.js";
import type { UserPolicyInputsSource } from "../user-placement-document.js";
import type { parseGatewayVmSpec } from "../vm-gateway-runtime.js";

export type ControllerStopper = () => void;

export interface ControllerTaskDeps {
  store: PlatformStateStore;
  kubeOps?: KubeOps;
  ensureGatewayAuthSecret: AuthSecretEnsurer["ensureAuthSecret"];
  startDisruptionObserver?: () => ControllerStopper;
  heldNativeReturnRepairAvailable?: boolean;
  sharedHeldReturnMaintenance?: SharedHeldReturnMaintenanceAdmin;
  observeHeldNativeStoppedOriginal?: unknown;
  observeHeldNativeOriginalRestart?: unknown;
  requestNativeReturnSourceRecovery?: HttpServerDeps["requestNativeReturnSourceRecovery"];
}

type MigrationClientUser = (resolveSync: (gatewayId: string) => string) => ReturnType<typeof createMigrationClient>;

export interface ControllerTaskComposition<D extends ControllerTaskDeps> {
  namespace: string;
  log: (message: string) => void;
  logger: Pick<Logger, "warn" | "error" | "debug">;
  httpPort: number;
  heartbeatPollMs: number;
  helmRecoveryStaleMs: number;
  helmRecoverySweepMs: number;
  gatewayVmSpec: ReturnType<typeof parseGatewayVmSpec> | null;
  vmEnvironment: "test" | "prod";
  environmentSettings: Pick<ReturnType<typeof deploymentSettingsForRuntime>, "clusterProjectId">;
  centralReleaseRouteDeps: Pick<HttpServerDeps, "releaseEnvironment" | "releaseAuthority">;
  requireEnv: (name: string, why: string) => string;
  startReconciler: (deps: D & { informer: FleetInformer; signal?: AbortSignal }) => ControllerStopper;
  requestImmediateReconcileTick?: (gatewayId: string) => void;
  startOperationWorker: (deps: D, informer?: FleetInformer, signal?: AbortSignal) => ControllerStopper;
  verifySharedStores?: import("@octogee/core/durable-user-rebuild").VerifySharedStores;
  startOperationQueueDrain: (deps: D, intervalMs?: number, signal?: AbortSignal) => ControllerStopper;
  buildGatewayHeartbeatPollerDeps: (store: PlatformStateStore, log: (message: string) => void, privateKey: string, informer: FleetInformer) => GatewayHeartbeatPollerDeps;
  createMigrationClientUser: (store: PlatformStateStore, privateKey: string, log: (message: string) => void) => MigrationClientUser;
  buildStrandedSourceGateway: (store: PlatformStateStore, client: MigrationClientUser) => ReturnType<typeof strandedSourceGatewayCalls>;
  resolveGatewayFleetUrl: (store: PlatformStateStore, gatewayId: string, options?: { allowUnready: boolean }) => Promise<string>;
  createGatewayComputeClient: (store: PlatformStateStore, log: (message: string) => void) => ReturnType<typeof createGatewayVmClient>;
  migrationIdForOperation: (operationId: string) => string;
  isRecoverableGatewayRelease: (store: PlatformStateStore, gatewayId: string) => Promise<boolean>;
  gatewayRuntimeMutationAllowed: (store: PlatformStateStore, gatewayId: string) => Promise<boolean>;
  observeEphemeralNodeWithCompute: (store: PlatformStateStore, log: (message: string) => void) => ObserveEphemeralNodeExclusion;
  createUserHomeServices: (store: PlatformStateStore, log: (message: string) => void, journal?: HomeServiceJournal) => ReturnType<AdminUserHome["services"]>;
  buildUserSignInHosts: (log: (message: string) => void) => UserSignInHosts;
  cleanupUncommittedSharedRebuildStores?: HttpServerDeps["cleanupUncommittedSharedRebuildStores"];
}

export interface ControllerBackgroundTasksInput<D extends ControllerTaskDeps> {
  addProductAdminRoutes?: ProductAdminRoutes;
  userAccounts: UserAccounts;
  agentStoreCells?: AgentStoreCellAllocationConfig | null | undefined;
  discoverDeletionProductContext?: ((uid: string) => Promise<ProductContext>) | undefined;
  productAdminUserDetail?: AdminUserProductDetail | undefined;
  accounts: UserAccountReader;
  userDirectory: AdminUserDirectorySource;
  userSpend: AdminUserSpendDeps | null;
  adminIdentity: IdentityProvider;
  policyInputs: UserPolicyInputsSource;
  placement?: PlacementProductFactory | undefined;
  sizing: ReturnType<typeof controllerSizingReaders>;
  suspendSignIn: (uid: string) => Promise<void>;
  deps: D;
  helm: HelmRunner;
  fleetControllerPrivateKey: string;
  platformArtifact: GatewayArtifact;
  controllerStartedAt: number;
  readInstalledSharedRelease: ReturnType<typeof installedSharedReleaseReader>;
  provisioning: ProvisioningServiceRuntime | null;
  k8sClient?: K8sApiClient;
  k8sCacheRef?: { current?: FleetK8sInformerCache };
  leaderStatus?: () => HttpLeaderStatus;
  signal?: AbortSignal;
}

function adminUserHome<D extends ControllerTaskDeps>(controller: ControllerTaskComposition<D>, store: PlatformStateStore, spec: NonNullable<ControllerTaskComposition<D>["gatewayVmSpec"]>): AdminUserHome {
  return { environment: controller.vmEnvironment, subnetwork: spec.subnetwork, nativeZones: spec.zones, services: (journal) => controller.createUserHomeServices(store, controller.log, journal) };
}

function placementUserHome<D extends ControllerTaskDeps>(controller: ControllerTaskComposition<D>, store: PlatformStateStore): PlacementProductDeps["userHome"] {
  if (!controller.gatewayVmSpec) return undefined;
  const homeServices = controller.createUserHomeServices(store, controller.log);
  return {
    environment: controller.vmEnvironment,
    subnetwork: controller.gatewayVmSpec.subnetwork,
    nativeZones: controller.gatewayVmSpec.zones,
    ...homeServices.provider,
    copy: homeServices.copy,
  };
}

const GITEA_GATEWAY_KEY_GC_INTERVAL_MS = 60_000;
const GITEA_GATEWAY_KEY_GC_MAX_CALLS_PER_TICK = 480;
const GITEA_GATEWAY_KEY_GC_MIN_CALL_INTERVAL_MS = 100;
const GITEA_GATEWAY_KEY_GC_GRACE_MS = 10 * 60 * 1000;
const DEAD_GIT_KEY_HOLDER_MIN_ABSENCE_MS = 10 * 60 * 1000;

function releasingDeadKeyHolders(
  read: () => Promise<GitKeyHolders>,
  provisioning: ProvisioningServiceRuntime | null,
  mode: GitKeySweepMode,
  log: (message: string) => void,
): () => Promise<GitKeyHolders> {
  if (provisioning === null) return read;
  return readLiveKeyHoldersReleasingDead(read, { keys: provisioning.client, mode, minAbsenceMs: DEAD_GIT_KEY_HOLDER_MIN_ABSENCE_MS, now: () => Date.now(), log });
}

function adminNativeReturnOptions(deps: ControllerTaskDeps) {
  return {
    heldNativeReturnRepairAvailable: deps.heldNativeReturnRepairAvailable,
    sharedHeldReturnMaintenance: deps.sharedHeldReturnMaintenance,
    observeHeldNativeStoppedOriginal: deps.observeHeldNativeStoppedOriginal,
    observeHeldNativeOriginalRestart: deps.observeHeldNativeOriginalRestart,
    requestNativeReturnSourceRecovery: deps.requestNativeReturnSourceRecovery,
  };
}

function stalledOperationObserverDeps<D extends ControllerTaskDeps>(controller: ControllerTaskComposition<D>, store: PlatformStateStore) {
  return { store, verifySharedStores: controller.verifySharedStores, namespace: controller.namespace, log: controller.log, intervalMs: STALLED_OPERATION_OBSERVE_MS, now: () => Date.now() };
}

function connectorGrantRevoker(store: PlatformStateStore, log: (message: string) => void) {
  const decryptSecret = createConnectorSecretDecryptor();
  return (uid: string) => revokeAllConnectorGrantsForUser(uid, CONNECTOR_OAUTH_REVOCATION_TARGETS, {
    secrets: store.secrets, decryptSecret, logger: { warn: log },
  });
}

function parseAdminRateLimitMax(raw: string | undefined): number {
  if (!raw) return 0;
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : 0;
}

export function startControllerHttpServer<D extends ControllerTaskDeps>(
  controller: ControllerTaskComposition<D>,
  {
    addProductAdminRoutes,
    userAccounts,
    agentStoreCells,
    discoverDeletionProductContext,
    productAdminUserDetail,
    accounts,
    userDirectory,
    userSpend,
    adminIdentity,
    sizing,
    suspendSignIn,
    deps,
    fleetControllerPrivateKey,
    platformArtifact,
    controllerStartedAt,
    readInstalledSharedRelease,
    provisioning,
    leaderStatus,
  }: ControllerBackgroundTasksInput<D>,
): ControllerStopper {
  if (!deps.kubeOps) {
    throw new Error("controller HTTP server requires Kubernetes operations");
  }
  const kubeOps = deps.kubeOps;
  const migrationClient = controller.createMigrationClientUser(deps.store, fleetControllerPrivateKey, controller.log);
  const strandedSourceGateway = controller.buildStrandedSourceGateway(deps.store, migrationClient);
  const verifyDurableRebuildPreflight = createDurableRebuildPreflightVerifier({
    store: deps.store, privateKey: fleetControllerPrivateKey,
    resolveGatewayUrl: gatewayId => controller.resolveGatewayFleetUrl(deps.store, gatewayId, { allowUnready: true }),
    log: controller.log,
  });
  const revokeConnectorGrantsForUser = connectorGrantRevoker(deps.store, controller.log);
  const adminRateLimitMax = parseAdminRateLimitMax(process.env.ADMIN_RATE_LIMIT_MAX);
  return startHttpServer({
    addProductAdminRoutes,
    ...(adminRateLimitMax > 0 ? { adminRateLimitMax } : {}),
    ...(leaderStatus ? { leaderStatus } : {}),
    userAccounts,
    agentStoreCells,
    discoverDeletionProductContext,
    productAdminUserDetail,
    userSignIn: controller.buildUserSignInHosts(controller.log),
    store: deps.store,
    accounts,
    userDirectory,
    userSpend,
    log: controller.log,
    port: controller.httpPort,
    identity: adminIdentity,
    provisionGatewayAuthSecret,
    listGatewayBuilds,
    ...controller.centralReleaseRouteDeps,
    verifyDurableRebuildPreflight,
    reviewBuilderOwnerProduct: createBuilderOwnerProductReview(controller.namespace, spawnKubectl),
    platformArtifact, readInstalledSharedRelease,
    controllerStartedAt,
    provisioning: provisioning?.client ?? null,
    gatewayGitKeys: provisioning?.client ?? null,
    provisioningReadiness: provisioning?.sync.readiness,
    provisioningSync: provisioning?.sync,
    readGatewayPodDiagnostics: (gatewayId) => kubeOps.readGatewayPodDiagnostics({ namespace: controller.namespace, gatewayId }),
    readGatewayPodDiagnosticsBatch: (gatewayIds) => kubeOps.readGatewayPodDiagnosticsBatch({ namespace: controller.namespace, gatewayIds }),
    ...(controller.requestImmediateReconcileTick ? { requestGatewayReconcile: controller.requestImmediateReconcileTick } : {}),
    ...adminNativeReturnOptions(deps),
    strandedSource: strandedSourceGateway,
    ...(controller.cleanupUncommittedSharedRebuildStores
      ? { cleanupUncommittedSharedRebuildStores: controller.cleanupUncommittedSharedRebuildStores }
      : {}),
    ...(controller.gatewayVmSpec ? { userHome: adminUserHome(controller, deps.store, controller.gatewayVmSpec) } : {}),
    readHostedSizingKey: sizing.readHostedSizingKey,
    logs: {
      source: controller.environmentSettings.clusterProjectId
        ? createCloudLoggingSource(`projects/${controller.environmentSettings.clusterProjectId}`)
        : null,
      namespace: controller.namespace,
    },
    suspendAuthUser: suspendSignIn,
    revokeConnectorGrantsForUser,
  });
}

export function startLeaderBackgroundTasks<D extends ControllerTaskDeps>(
  controller: ControllerTaskComposition<D>,
  {
    policyInputs,
    placement,
    sizing,
    deps,
    helm,
    fleetControllerPrivateKey,
    platformArtifact,
    controllerStartedAt,
    readInstalledSharedRelease,
    provisioning,
    k8sClient,
    k8sCacheRef,
    signal,
  }: ControllerBackgroundTasksInput<D>,
): ControllerStopper[] {
  if (!deps.kubeOps) {
    throw new Error("controller background tasks require Kubernetes operations");
  }
  const informer = createFleetInformer({
    store: deps.store,
    log: controller.log,
    ...(k8sClient ? { k8sClient, k8sNamespace: controller.namespace } : {}),
  });
  if (k8sCacheRef) k8sCacheRef.current = informer.k8sCache;
  const stopReconciler = controller.startReconciler({ ...deps, informer, signal });
  const stopWorker = controller.startOperationWorker(deps, informer, signal);
  const stopOperationQueueDrain = controller.startOperationQueueDrain(deps, undefined, signal);
  const stopPoller = startGatewayHeartbeatPoller(
    controller.buildGatewayHeartbeatPollerDeps(deps.store, controller.log, fleetControllerPrivateKey, informer),
    controller.heartbeatPollMs,
    signal,
  );
  const migrationClient = controller.createMigrationClientUser(deps.store, fleetControllerPrivateKey, controller.log);
  const strandedSourceGateway = controller.buildStrandedSourceGateway(deps.store, migrationClient);
  const stopStuckOpReaper = startStuckOpReaper({
    store: deps.store,
    log: controller.log,
    intervalMs: 60_000,
    stalenessMs: 15 * 60 * 1000,
    now: () => Date.now(),
    controllerStartedAt,
    restoreStrandedSources: createStrandedSourceRetry({ store: deps.store, ...strandedSourceGateway, log: controller.log, now: () => Date.now() }).start,
  });
  const stopStalledOperationObserver = startStalledOperationObserver(stalledOperationObserverDeps(controller, deps.store));
  const stopSchedulerHandoffRelease = startSchedulerHandoffRelease({
    store: deps.store,
    log: controller.log,
    intervalMs: 60_000,
    now: () => Date.now(),
    migrationIdForOperation: controller.migrationIdForOperation,
    gatewayExists: async (gatewayId) => (await deps.store.fleetRegistry.get(gatewayId)) !== null,
    scheduler: async (gatewayId, request) => {
      const url = await controller.resolveGatewayFleetUrl(deps.store, gatewayId);
      return migrationClient(() => url).scheduler({ ...request, gatewayId });
    },
  });
  const stopNativeReturnHoldReaper = startNativeReturnHoldReaper({
    store: deps.store,
    vm: controller.createGatewayComputeClient(deps.store, controller.log),
    informer,
    log: controller.log,
    intervalMs: 60_000,
    now: () => Date.now(),
  });
  const kubeOps = deps.kubeOps;
  const keySweepApiUrl = controller.requireEnv("GIT_API_URL", "the Gitea gateway key sweep requires it");
  const keySweepToken = controller.requireEnv("GIT_API_TOKEN", "the Gitea gateway key sweep requires it");
  const keySweepMode = parseGiteaGatewayKeyGcMode(process.env.GITEA_GATEWAY_KEY_GC_MODE);
  const readLiveKeyHolders = () => readFleetLiveKeyHolders({
    informer,
    store: deps.store,
    readGatewayPodDiagnosticsBatch: (gatewayIds) =>
      kubeOps.readGatewayPodDiagnosticsBatch({ namespace: controller.namespace, gatewayIds }),
  });
  const stopGiteaGatewayKeyGc = startGiteaGatewayKeyGc({
    git: createGiteaGitHost({
      apiBaseUrl: keySweepApiUrl,
      token: () => keySweepToken,
    }),
    readLiveKeyHolders: releasingDeadKeyHolders(readLiveKeyHolders, provisioning, keySweepMode, controller.log),
    mode: keySweepMode,
    maxCallsPerTick: GITEA_GATEWAY_KEY_GC_MAX_CALLS_PER_TICK,
    minCallIntervalMs: GITEA_GATEWAY_KEY_GC_MIN_CALL_INTERVAL_MS,
    graceMs: GITEA_GATEWAY_KEY_GC_GRACE_MS,
    intervalMs: GITEA_GATEWAY_KEY_GC_INTERVAL_MS,
    now: () => Date.now(),
    sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    log: controller.log,
  });
  const stopIsolatedPodBlockerObserver = startIsolatedPodBlockerObserver({
    store: deps.store,
    readBlocker: (gatewayId, { ephemeralHome }) =>
      readIsolatedPodBlocker({ runKubectl: spawnKubectl, namespace: controller.namespace }, { gatewayId, now: Date.now(), ephemeralHome }),
    now: () => Date.now(),
    log: controller.log,
    intervalMs: ISOLATED_POD_BLOCKER_OBSERVE_MS,
  });
  const stopHelmRecoverySweeper = startHelmRecoverySweeper({
    listPending: () => helm.listPendingReleases({ namespace: controller.namespace }),
    isRecoverableRevision: (gatewayId) => controller.isRecoverableGatewayRelease(deps.store, gatewayId),
    recover: (gatewayId) => runGatewayRuntimeExclusive(async () => {
      if (!(await controller.isRecoverableGatewayRelease(deps.store, gatewayId)) || !(await controller.gatewayRuntimeMutationAllowed(deps.store, gatewayId))) {
        throw new Error('gateway Helm recovery authority unavailable');
      }
      return helm.recoverRelease({ namespace: controller.namespace, gatewayId });
    }),
    now: () => Date.now(),
    staleMs: controller.helmRecoveryStaleMs,
    intervalMs: controller.helmRecoverySweepMs,
    log: controller.log,
  });
  const userHome = placement ? placementUserHome(controller, deps.store) : undefined;
  const stopPlacement = startPlacement(placement, {
    store: deps.store,
    placementAutomation: createPlacementAutomationGate({
      store: deps.store,
      now: () => Date.now(),
      log: controller.log,
      warn: (message) => controller.logger.warn(message),
    }),
    informer,
    policyInputs,
    readSizingKey: sizing.readSizingKey,
    namespace: controller.namespace,
    platformArtifact, readInstalledSharedRelease,
    now: () => Date.now(),
    log: controller.log,
    error: (message) => controller.logger.error(message),
    debug: (message) => controller.logger.debug(message),
    ensureAuthSecret: deps.ensureGatewayAuthSecret,
    readGatewayPodDiagnostics: deps.kubeOps.readGatewayPodDiagnostics,
    readGatewayPodDiagnosticsBatch: deps.kubeOps.readGatewayPodDiagnosticsBatch,
    observeEphemeralNodeExclusion: controller.observeEphemeralNodeWithCompute(deps.store, controller.log),
    ...(userHome ? { userHome } : {}),
  });
  const stopDisruptionObserver = deps.startDisruptionObserver?.() ?? (() => undefined);
  return [
    stopReconciler,
    stopWorker,
    stopOperationQueueDrain,
    stopPoller,
    stopStuckOpReaper,
    stopStalledOperationObserver,
    stopSchedulerHandoffRelease,
    stopNativeReturnHoldReaper,
    stopGiteaGatewayKeyGc,
    stopHelmRecoverySweeper,
    stopIsolatedPodBlockerObserver,
    stopPlacement,
    stopDisruptionObserver,
    () => {
      if (k8sCacheRef && k8sCacheRef.current === informer.k8sCache) {
        k8sCacheRef.current = undefined;
      }
      informer.stop();
    },
  ];
}

export function startControllerTasks<D extends ControllerTaskDeps>(
  controller: ControllerTaskComposition<D>,
  input: ControllerBackgroundTasksInput<D>,
): ControllerStopper[] {
  const leaderStoppers = startLeaderBackgroundTasks(controller, input);
  const stopInformer = leaderStoppers.pop();
  const stopHttp = startControllerHttpServer(controller, input);
  return [
    ...leaderStoppers,
    stopHttp,
    ...(stopInformer ? [stopInformer] : []),
    input.policyInputs.stop,
  ];
}


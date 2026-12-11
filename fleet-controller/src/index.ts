import { reconcileSupersededSharedPlacement } from "./lib/superseded-shared-placement.js";
import { isDeletionOwnedBuilderCustody } from "./lib/deletion-owned-builder-custody.js";
import { finishRebuildAwareRetirement, hasRebuildRetirementCustody, scheduleExpiredRebuildCandidateRetirement, scheduleRebuildSourceRetirement } from "./lib/rebuild-source-retirement.js";
import { isInactiveRetiredNativeVmForSuspension, readRetiredNativeVmEvidence } from "./lib/user-ops/retired-native-vm-erasure.js";
import { deletionVerificationOwnerDigest } from "./lib/user-ops/deletion-verification.js";
import { nativeReturnSharedStoreHandoffDenied } from "@octogee/core/fleet-state";
import type { CompensatingNativeReturnClaimGate } from "./lib/compensating-native-return.js";
import { gatewayRetirementUninstaller, type GatewayRetirementUninstallPolicy } from "./lib/gateway-retirement-uninstaller.js";
import type { SharedHeldReturnMaintenanceAdmin } from "@octogee/core/fleet-state";
import { persistOperationCompletion } from "./legacy-migration-recovery.js";
import type { HobbyCheckpointPod } from "./helm-runner.js";
import { installDefaultUserEntitlements, userEntitlements } from "@octogee/shared/types/user-entitlements";
import { createUserActivationRollRecoveryOwner } from './user-activation-roll-recovery-owner.js';
import { hasUserActivationTargetRollback, readUserActivationRollRecoveryCustody } from './user-activation-roll-recovery.js';
import { createMigrationAgentStorePreparer, readUserAgentStoreInventory, type PrepareMigrationAgentStores } from "./migration-agent-stores.js";
import { prepareIsolatedRecoveryTarget } from "./isolated-recovery-target.js";
import { createGatewayCredentialEnsurers, resolveStoredGatewayAgentStoreShardId } from "./gateway-credential-ensurers.js";
import { verifySharedStoreCustody, createAgentStoreCredentialProvisioner, createAgentStoreCredentialRevoker, createAgentStoreCredentialRetirementVerifier, createAgentStoreOwnershipTransferer, assertNoUserAgentStores, eraseUserAgentStores, cleanupUncommittedSharedRebuildStores } from "@octogee/core/agent-store-credentials";
import { createAgentStoreCellRegistryFromEnv, resolveAgentStoreCellAllocationFromEnv, type AgentStoreCellRegistry } from "@octogee/core/agent-store-cells";
import { createUserAgentStoreErasure, preserveUserGatewayRetirement, type SharedAgentErasureSource } from "./lib/user-ops/agent-store-erasure.js";
import { eraseUserComputerStorage } from "./lib/user-home-erasure.js";
import { rearmArchiveBeforeAccountOperation, settleInterruptedHomeArchiveForErasure } from "./lib/recover-home-archive.js";
import { createUserHomeProvider } from "./lib/user-home-provider.js";
import { createHomeCopyClient } from "./lib/compute-home-copy.js";
import type { ComputeRequest } from "./lib/compute-vm.js";
import { assertIsolatedRuntimeStorage } from "./isolated-runtime-storage.js";
import {
  ensureIsolatedPodHome,
  isolatedPodHomeSizeGiB,
} from "./isolated-pod-home.js";
import { runNormalFleetMutation } from "@octogee/core/normal-fleet-mutation";
import { platformStateStoreFromEnvironment, MissingRecordError, type WorkspaceProject, type FleetHeartbeatReport, type FleetRegistryRecord, type GatewayRoot, type OpaqueMap, type GatewayRootFields, type OperationRecord, type PlatformStateStore, type PlatformStateTransaction, type Stored, type FleetRegistryInventory } from "@octogee/core/platform-state";
import { restartGatewayProcess, restartGatewayDeployment } from './lib/runtime-restart-transport.js';
import { assertMigrationRestartUnfenced } from './lib/runtime-restart-coordinator.js';
import { assertOwnerOperationUnfenced } from './lib/vm-recovery-fence.js';
import { runGatewayRuntimeExclusive, withGatewayRuntimeMutation } from './lib/gateway-runtime-mutation.js';
import { createRetainedSourceTransfer, type RetainedSourceContext } from './lib/retained-source-transfer.js';
import { sourceTransferBlocksRelease } from './lib/source-transfer-execution.js';
import { reportMigrationProgress } from "@octogee/core/fleet-migration-client";
import { activeAutomaticSharedRebuild, fleetOperationLockResources } from "@octogee/core/fleet-operation-lock";
import { journalHandoffProgress, journalOperationProgress, type ProgressJournalDeps } from "./migration-progress-journal.js";
import { operationScopedLog } from "./operation-log-scope.js";
import { createNativeReturnSourceRecoveryOwner } from "./native-return-source-recovery.js";
import { createNativeReturnTargetRetirementVerifier } from "./lib/native-return-target-retirement.js";
import { prepareNativeVmReturn, releaseNativeReturnSourceRecoveryHold } from "./lib/native-vm-return.js";
import { retireNativeSchedulerBeforeStage } from "./lib/native-scheduler-retirement.js";
import { createAbandonedNativeSchedulerRecovery } from "./lib/native-return-scheduler-recovery.js";
import { randomUUID } from "node:crypto";
import { isDeepStrictEqual } from "node:util";
import {
  GLM_GATEWAYS_COLLECTION,
  resolveGatewayRuntime,
  isOperationAuditRow,
  isolatedGatewayServiceAccountName,
  gatewayVmPodName,
  resolveGatewayClass,
  isGatewayClass,
  isGatewayProfile,
  isGatewayVmImageObservation,
  isOperationStallParked,
  type GatewayClass,
  type HelmInstancesMap,
  type OperationAuditRecord,
  type Operation,
  type RuntimeUserIdentity,
} from "@octogee/shared/types/glm";
import {
  type GatewayMutableConfig,
} from "@octogee/shared/types/gateway-mutable-config";
import {
  gatewayHeartbeatMatchesImageTag,
} from "@octogee/shared/types/image-tag";
import {
  createBackgroundGatewayRecovery,
  type GatewayHeartbeatPollerDeps,
  heartbeatRecordFrom,
} from "./gateway-heartbeat-poller.js";
import { createFleetStateFetcher, readPrivateProjectAgentWorkspace, requestFleetState } from "./fleet-state-client.js";
import {
  createHelmSubprocessRunner,
  createLoggingHelmRunner,
  spawnHelm,
  type HelmRunner,
} from "./helm-runner.js";
import {
  createKubeSubprocessRunner,
  createLoggingKubeOps,
  type KubeOps,
} from "./lib/kube-ops.js";
import {
  createAuthSecretEnsurer,
  defaultRandomTokenHex,
  type AuthSecretEnsurer,
} from "./auth-secret-ensurer.js";
import { MIGRATE_USER_KIND } from "./operation-kinds.js";
import { createGatewayServiceAccountEnsurer } from "./gateway-service-account-ensurer.js";
import {
  pollerHeartbeatReport,
  readHeartbeatLiveness,
  readMountedUsers,
  heartbeatReportIsRedundant,
} from "./heartbeat-relocation.js";
import { createGatewayRuntimeConfigPreparer } from "./gateway-runtime-config.js";
import {
  projectGatewayDesiredRootForGateway,
  type GatewayRuntimeDoc,
  hasFreshReadyKubernetesObservation,
  type ReleasePayload,
} from "@octogee/shared/types/gateway-releases";
import {
  fleetControllerMayMarkGatewayLive,
  gatewayImageFor,
  gatewayImageIn,
  gatewayReleaseAuthorizesChartDrift,
  gatewayUpsertOptsFromRelease,
  markLiveRuntimePatch,
  deploymentIntentFingerprintForComparison,
  deploymentIntentMatchesWithReplicas,
  planGatewayConvergence,
  provisioningRuntimeDoc,
  requiresSurgeUserMigration,
  supersedingGatewayImageTag,
  type DurableGateway,
  type GatewayConvergenceAction,
  type ReadyVmObservation,
  type GatewayUpsertOpts,
  type ObservedHelmInstance,
} from "./converge-gateway.js";
import { isolatedPrelaunchReserved, readIsolatedPrelaunchRefresh, runtimeMatchesPrelaunchRelease } from "./isolated-prelaunch.js";

import {
  reconcileSurgeUserHandoff,
  SurgeAssignmentBusyError,
  type SurgeUserHandoffDeps,
  type SurgeUserHandoffResult,
  type SurgeReadyFleetState,
  type SurgePod,
} from "./surge-user-handoff.js";

import { readSurgeAssignments } from "./surge-orphan-assignment.js";
import {
  createSurgePodTransport,
  deleteSurgePod,
  deleteCancelledSurgePod,
  listSurgePods,
  readPodSystemConfigCommit,
  readSharedOpenClawLaunch,
} from "./surge-user-handoff-runtime.js";
import {
  createGatewayModelKeySecretEnsurer,
  gatewayModelKeySecretName,
  type GatewayModelKeySecretEnsurer,
} from "./model-key-secret-ensurer.js";
import {
  createConfiguredGatewayModelKeyIssuerBackend,
  createGatewayModelKeySourceIssuer,
  type GatewayModelKeySourceIssuer,
} from "./model-key-source-issuer.js";
import {
  spawnKubectl,
  syncEdgeIngress,
  type FleetGateway,
  type KubectlSubprocess,
} from "./fleet-ingress.js";
import {
  routeOperation,
  type OperationHandlers,
} from "./operation-router.js";
import { assertActiveOperationClaim, assertUserRestoreSettled, createOperationContext, operationElapsed } from "./operation-context.js";
import {
  compareOperationQueueOrder,
  decideOperationClaim,
  isSeriallyExclusiveKind,
  isUnstartedUserReturn,
  isUnstartedSharedPlacementMove,
  waitingForSharedStores,
  type OperationRef,
  type PendingOperationRef,
  usesOnlySharedDestinationWhileBackingOff,
} from "./operation-queue.js";
import { sharedDeparturesYieldingToRecoveredRollout, verifiedIncomingSharedMoveCanYield } from "./lib/owner-activation-queue.js";
import { recoveredSharedSurgeBuildMatches } from "./lib/recovered-shared-rollout.js";
import { queuedSharedMigrationNeverTouchedDestinationInStore } from "./lib/queued-shared-migration.js";
import { readOperationRolloutLanes, withOperationRolloutLane } from "./operation-rollout-lanes.js";
import {
  WAITING_FOR_ISOLATED_GATEWAY,
  buildOperationCompletionUpdate,
  operationFirstStartedAt,
  operationNeedsDurableRestartResume,
  shouldPersistClaimedOperationCompletion,
  verifiedDeletionCompletion,
} from "./operation-retry.js";
import { createAddGatewayHandler } from "./handlers/add-gateway.js";
import { createMigrateUserHandler, type MigrateUserDeps } from "./handlers/migrate-user.js";
import { createDurableRebuildRollbackHandler } from "./lib/durable-rebuild-rollback.js";
import { createCentralOpenClawRuntimeComparison } from "./lib/central-openclaw-runtime.js";
import { createPairedSharedRuntimeComparison } from "./lib/paired-shared-runtime-comparison.js";
import { immutableImageDigest, observedRebuildCandidateBuild, readVerifiedGatewayOpenClawBuild } from "./lib/verified-openclaw-build.js";
import { assertDurableRebuildRollbackClaimable, hasDurableRebuildRollback, assertPlannedRebuildReclaim, normalizeDurableConfigOmissions, recordDurableRebuildTargetProgress, reserveDurableRebuild, readDurableRebuildCandidateHome, readDurableRebuildProgress, readSharedRebuildAgentIds, saveDurableRebuild, setDurableRebuildSourceAdmission } from "@octogee/core/durable-user-rebuild";
import { createPlannedRebuildWriters } from "./lib/planned-rebuild-writers.js";
import type { NativeReturnBackupReaders, NativeReturnVerifiedBackup } from "./lib/held-native-return-backup.js";
import type { ReconcileHeldNativeOfflineSource } from "./lib/held-native-return-worker.js";
import { assertHeldNativeOfflineSourceClaimable, type HeldNativeOriginalRestartWitness, type HeldNativeReturnSelection, type HeldNativeStoppedOriginalWitness } from "@octogee/core/fleet-state";
import {
  migrationSourceReady,
  migrationTargetRootIsStable,
} from "./migration-root-stability.js";
import {
  assertGatewayRuntimeMutationUnfencedInStore,
  verifyGatewayRetirementClaimAtomic,
} from "@octogee/core/gateway-retirement-claim";
import { createRetireGatewayHandler } from "./handlers/retire-gateway.js";
import { readFileSync } from "node:fs";
import { createGatewayServiceAccountTeardown, gatewaysHaveGoogleServiceAccounts } from "./lib/gateway-gsa.js";
import { gatewayFleetBaseUrl, gatewayVmAddress } from "./lib/gateway-address.js";
import { createVmReadinessProbe, createSurgeEndpointLister, endpointFromVm } from "./vm-endpoints.js";
import {
  createRuntimeDispatchingHelmRunner,
  createVmGatewayRuntime,
  type VmGatewayRuntime,
  type VmGatewayRuntimeDeps,
  parseGatewayVmSpec,
  resolveIsolatedParking,
  stampGatewayRuntime,
} from "./vm-gateway-runtime.js";
import { createRestartGatewayHandler } from "./handlers/restart-gateway.js";
import { recoverSharedSourceRuntime } from "./lib/shared-source-runtime.js";
import { recoverSharedRestoreRuntime } from "./lib/shared-restore-runtime.js";
import { schedulerHandoffAwaitingRelease } from "./scheduler-handoff-release.js";
import { createRecycleGatewayHandler } from "./handlers/recycle-gateway.js";
import { createParkedPrewarmHandler } from "./handlers/parked-prewarm.js";
import { guestReleaseInstalled, hasCompleteGuestRelease, PARKED_PREWARM_KIND } from "@octogee/core/isolated-gateway-lifecycle";
import { createGatewayVmHandler, GATEWAY_VM_ACTIONS } from "./handlers/gateway-vm.js";
import { createHomeArchiveHandler } from "./handlers/home-archive.js";
import { createHomeBackupReleaseHandler } from "./handlers/home-backup-release.js";
import { RELEASE_RESTORED_HOME_BACKUP } from "@octogee/core/isolated-gateway-lifecycle";
import { resolveParkedHomeArchiveGrant } from "@octogee/core/admin-fleet-router";
import { createGatewayVmClient, ephemeralComputeWriterExcluded } from "./lib/compute-vm.js";
import { readComputeInstanceTermination } from "./lib/compute-instance-termination.js";
import type { ObserveEphemeralNodeExclusion } from "./gateway-kubernetes-observation.js";
import { pausedIsolatedRetirementSourceFencedOff } from "./lib/native-retirement-telemetry.js";
import { clearHomeCheckpointRequest, readHomeCheckpointCompletedAt, requestHomeCheckpoint } from "./lib/home-checkpoint.js";
import { clearParkedVm, readParkedVm } from "./lib/parked-vm.js";
import {
  closeUnstartedCrossBuildEnvironmentRollout,
  createRolloutHandler,
  initialGatewayReleasePending,
  type RequiresInitialGatewayRelease,
  activateGatewayDesiredRelease,
  type GatewayRolloutActivationGuard,
} from "./handlers/rollout.js";
import {
  createDeprovisionUserHandler,
  type UserCleanupContext,
} from "./handlers/deprovision-user.js";
import { createSuspendUserHandler } from "./handlers/suspend-user.js";
import { createEraseUserHandler } from "./handlers/erase-user.js";
import { loadUserCleanupContext } from "./lib/user-ops/cleanup-context.js";
import type { UserAccounts } from "@octogee/core/admin-user-router";
import {
  noAdminUserDirectorySource,
  type AdminUserDirectorySource,
  type AdminUserProductDetail,
  type AdminUserSpendDeps,
} from "@octogee/core/admin-user-directory-router";
import { createMattermostChannelHost, type ManagedChannelHost } from "@octogee/core/channel-host";
import { createGiteaGitHost } from "@octogee/core/git-host";
import type { UserAccountReader } from "@octogee/core/user-account";
import { platformStateUserAccountReader, platformStateUserAccounts } from "@octogee/core/platform-state-user-accounts";
import { createUnmountFromGateway } from "./lib/user-ops/unmount-gateway.js";
import { isRetiredSharedGatewayForDeletion, retiredSharedGatewayRuntimeAbsent } from "./lib/user-ops/retired-shared-gateway.js";
import { nukeUserCloudSide, type NukeCloudDeps } from "./lib/user-ops/nuke-cloud.js";
import { markCloudTeardown } from "@octogee/core/provisioning-sync";
import { markSuspendedAndReleaseErasure } from "./lib/user-ops/erasure-release.js";
import {
  productVerificationJobPatch,
  verifiedDeletionJobPatch,
} from "./lib/user-ops/deletion-job.js";
import { buildAnonymousOperationalArchive } from "./lib/user-ops/deletion-archive.js";
import { eraseUserRecords, remainingUserRecords, type ErasureProvisioning } from "./lib/user-ops/user-platform-state-erasure.js";
import type {
  ProductContext,
  ProductUserLifecycle,
  ProductUserLifecycleFactory,
  UserDataScope,
} from "./lib/user-ops/user-lifecycle-product.js";
import { createGcsUserBlobErasure } from "./lib/user-ops/gcs-blob-erasure.js";
import { createS3UserBlobErasure } from "./lib/user-ops/s3-blob-erasure.js";
import { controllerSizingReaders, platformStateUserDocuments, type UserDocuments } from "./user-documents.js";
import {
  createProvisioningServiceRuntime,
  type ProvisioningProjectionFactory,
  type ProvisioningServiceRuntime,
} from "./provisioning-service-runtime.js";
import type { ProvisioningServiceClient } from "@octogee/core/provisioning-service-client";
import type { GatewayGitKeyRelease } from "@octogee/core/gateway-root-deletion";
import {
  gatewayScopedJobId,
  sendSignedFleetHttpWithLegacyFallback,
} from "@octogee/core/fleet-signature";
import {
  readByotSnapshotProjection,
  collectStoredProjectAgentStates,
} from "@octogee/core/user-snapshot-mapping";
import {
  GATEWAY_UNREACHABLE_AFTER_MS,
  MIGRATION_UNMOUNT_TIMEOUT_MS,
  SIGNATURE_HEADER,
} from "@octogee/shared/types/fleet-controller";
import {
  gatewayAuthorizationFromRootDocument,
  readGatewayArtifactInStore,
  readGatewayAuthorizationInStore,
  type GatewayRootReader,
  type GatewayRuntimeReader,
  type GatewayStateReader,
} from "@octogee/core/gateway-live-release";
import {
  combineIdentityProviders,
  googleIdentityFromEnvironment,
  oidcIdentityFromEnvironment,
  operatorKeyIdentityFromEnvironment,
  type IdentityProvider,
} from "@octogee/core/identity-provider";
import { assertSharedDurableSourceCapability, assertSharedFreshRuntimeEligibility, createMigrationClient, requestDurableRebuildPreflight } from "@octogee/core/fleet-migration-client";
import { strandedSourceGatewayCalls } from "@octogee/core/stranded-source-restore";
import {
  userMigrationV2GatewayRootFence,
  isUserMigrationV2Transition,
} from "@octogee/core/user-migration-v2";
import { abortRetainedSourceImport, createRsyncMigrationTransfer, createSubprocessCommandRunner, fetchFleetMigrationRequest, resolveMigrationRecoveryUrl } from "./lib/migration-rsync-transfer.js";
import { readTransferAttemptForCleanup } from "./lib/migration-transfer-lease.js";
import {
  beginUserRestore,
  acknowledgeUserRestore,
  commitCutoverAtomic,
  commitDisklessSharedRecovery,
  readDisklessActivationWriterExcluded,
  readDisklessSharedFreshPreflight,
  hasBoundFreshBuilderRestoreStores, readUserRestoreAuthoritySnapshot,
  markAssignmentState,
  markSharedSurgeForwardRecovery,
  rebindSharedSurgeForwardRecovery,
  setWorkspaceMigrationPhase,
  clearWorkspaceMigrationPreparation,
  completeWorkspaceMigrationRecovery,
  assertWorkspaceMigrationRecoveryAuthority,
  assertWorkspaceMigrationSourcePreparationAuthority,
  assertSharedHeldReturnMaintenanceUnfenced,
  nativeReturnAllowsSharedDeparture,
  readNativeReturnTargetDrain,
  type CutoverDeps,
  type FleetStateDeps,
} from "@octogee/core/fleet-state";
import type { SizingKeyReader } from "@octogee/core/sizing-key";
import {
  deleteSecret,
  readSecretWithLabels,
  isSecretNotFound,
  writeSecret,
} from "@octogee/core/secret-store";
import {
  createCentralReleaseAuthority,
} from "@octogee/core/artifact-registry";
import {
  deploymentSettingsForRuntime,
  requireHostedDeploymentSettings,
} from "@octogee/core/deployment-environment";
import { revokeAllConnectorGrantsForUser } from "@octogee/core/connector-revocation";
import { CONNECTOR_OAUTH_REVOCATION_TARGETS } from "@octogee/shared/types/connectors";
import { projectRepoSourceFromDoc } from "@octogee/shared/types/project";
import { GoogleAuth } from "google-auth-library";
import { type ProductAdminRoutes } from "./http-server.js";
import {
  createK8sApiClient,
  createNodeK8sTransport,
  loadInClusterK8sConfig,
  type FleetK8sInformerCache,
  type K8sApiClient,
} from "./k8s-api-client.js";
import {
  createLeaderElectionConfigFromEnv,
  createLeaseLeaderElector,
} from "./leader-election.js";
import type { HomeServiceJournal } from "./admin-isolated-capabilities.js";
import { createConnectorSecretDecryptor } from "./connector-secret-decryption.js";
import {
  assertUserRestoreNotInProgress,
  cancelUserMigrationsForSuspension,
  deactivateUserVisibility,
  releaseUserPlacement,
  revokeOwnerModelBrokerTokens,
} from "./lib/user-ops/user-suspension-runtime.js";
import {
  ensureOwnedGatewaysRetired,
} from "./lib/user-ops/user-gateway-retirement.js";
import {
  setProvisioningMetricsSource,
} from "./metrics.js";
import { startDisruptionObserver } from "./disruption-observer.js";
import { createLogger, debugFromEnv } from "./lib/logger.js";
import {
  assignedSlugsFromUserMirror,
  type FleetInformer,
} from "./fleet-informer.js";
import { recoverControllerOrphanedOperations } from "./stuck-op-reaper.js";
import { claimCrashLoopEviction } from "./surge-crashloop-eviction.js";
import { resumeOrphanedRunningOps } from "./resume-orphaned-ops.js";
import { computeChartFingerprint } from "./chart-fingerprint.js";
import { startSharedGatewayRetirementLoop } from "./shared-gateway-retirement-loop.js";
import { gatewayDeploymentSettings, installedSharedReleaseReader } from "./shared-release-selection.js";
import { type PlacementProductFactory } from "./placement-product.js";
import { startReconcileLoop, type ReconcileTickRequests } from "./background/reconciler.js";
import { operationFromRecord, startOperationWorkerLoop } from "./background/operation-worker.js";
import { OPERATION_QUEUE_DRAIN_MS_DEFAULT, startOperationQueueDrainLoop } from "./background/operation-queue-drain.js";
export { GATEWAY_RECHECK_MS } from "./background/reconciler.js";
export { reconcileRelevantDeliveryGatewayIds, reconcileRelevantRootDeliveryGatewayIds } from "./background/reconciler.js";
export { OPERATION_QUEUE_DRAIN_MS_DEFAULT } from "./background/operation-queue-drain.js";
import {
  startControllerHttpServer as startControllerHttpServerTask,
  startControllerTasks,
  startLeaderBackgroundTasks as startLeaderBackgroundTasksTask,
  type ControllerBackgroundTasksInput,
  type ControllerStopper,
  type ControllerTaskComposition,
} from "./background/controller-tasks.js";
import {
  platformGatewayArtifactFromEnvironment,
  writePlatformReleaseRecord,
} from "./platform-release.js";
import { VmCreationPendingError, VmPausePendingError, FinalHomeCheckpointPendingError, clearReplacedVm } from "./vm-lifecycle.js";
import { createCachedApiServerEgressResolver } from "./apiserver-egress.js";
import { noUserPolicyInputs, type UserPolicyInputsSource } from "./user-placement-document.js";
import type {
  FleetBrokerChannelBinding,
  FleetBrokerProjectCheckoutScope,
  FleetBrokerProjectRestore,
  FleetBrokerUserSnapshot,
} from "@octogee/shared/types/fleet-broker";

const logger = createLogger({
  debug: debugFromEnv(),
});
const log = operationScopedLog((msg: string) => logger.legacy(msg));
const RECONCILE_RETRY_MS_DEFAULT = 30_000;
const DISRUPTION_OBSERVER_MS = parseNonNegativeInt(
  process.env.DISRUPTION_OBSERVER_MS,
  15_000,
);
const RECONCILE_SAFETY_REFRESH_MS_DEFAULT = 10 * 60_000;

const GATEWAY_CHART = process.env.GATEWAY_CHART ?? "/charts/octogee-gateway";
const GATEWAY_VM_SPEC = process.env.GATEWAY_VM_SPEC_JSON ? parseGatewayVmSpec(process.env.GATEWAY_VM_SPEC_JSON) : null;
const GATEWAY_VM_HOST_ALIASES = ["octogee-api", "mattermost", "octogee-gitea-http", "octogee-gitea-ssh", "llm-broker", "octogee-npm-cache-proxy"] as const;
const vmGatewayRuntimeRef: { current?: VmGatewayRuntime } = {};
const NAMESPACE = (function () {
  const namespace = process.env.K8S_NAMESPACE;
  if (!namespace) {
    throw new Error("K8S_NAMESPACE is required for glm-controller");
  }
  return namespace;
})();
const ENVIRONMENT_SETTINGS = deploymentSettingsForRuntime({
  namespace: NAMESPACE,
  targetId: process.env.DEPLOYMENT_TARGET_ID,
});
const environmentName = ENVIRONMENT_SETTINGS.name;
const hostedRelease = ENVIRONMENT_SETTINGS.clusterProjectId
  ? requireHostedDeploymentSettings(ENVIRONMENT_SETTINGS)
  : null;
const CENTRAL_RELEASE_ROUTE_DEPS = hostedRelease && (environmentName === "test" || environmentName === "prod")
  ? {
      releaseEnvironment: environmentName,
      releaseAuthority: createCentralReleaseAuthority({
        project: hostedRelease.artifactRegistryProjectId,
        location: hostedRelease.artifactRegistryLocation,
        repository: hostedRelease.artifactRegistryName,
      }),
    } as const
  : { releaseEnvironment: null };

const centralOpenClawRuntimeComparison = hostedRelease
  ? createCentralOpenClawRuntimeComparison({
      repository: `${hostedRelease.artifactRegistryLocation}-docker.pkg.dev/${hostedRelease.artifactRegistryProjectId}/${hostedRelease.artifactRegistryName}`,
      accessToken: async () => {
        const auth = new GoogleAuth({ scopes: ["https://www.googleapis.com/auth/cloud-platform.read-only"] });
        const token = await auth.getAccessToken();
        if (!token) throw new Error("Artifact Registry access token is unavailable");
        return token;
      },
      log,
    })
  : undefined;

const GATEWAY_VALUES_FILE = (function () {
  const explicit = process.env.GATEWAY_VALUES_FILE;
  if (explicit) return explicit;
  return `${GATEWAY_CHART}/${ENVIRONMENT_SETTINGS.gatewayValuesFile}`;
})();
const VM_ENVIRONMENT = NAMESPACE.endsWith("-test") ? "test" : "prod";

const FLEET_CONTROLLER_PORT = process.env.FLEET_CONTROLLER_PORT ?? "3003";
const GATEWAY_HEARTBEAT_POLL_MS = 5_000;
const GATEWAY_HEALTH_TIMEOUT_MS = 5_000;
export const ADD_GATEWAY_DEPLOYMENT_READY_TIMEOUT_MS = 30 * 60_000;
const HTTP_PORT = parseInt(process.env.HTTP_PORT ?? "8080", 10);

function migrationIdForOperation(operationId: string): string {
  return `mig-${operationId}`;
}

// Lets out-of-loop callers (the roll arm's pacing, the rollout op handler)
// nudge the reconciler without holding a reference to its closure; installed by
// startReconciler.
const requestReconcileTickRef: ReconcileTickRequests = {};

export function requestGatewayRecheck(gatewayId: string): void {
  requestReconcileTickRef.recheck?.(gatewayId);
}

const HELM_RECOVERY_SWEEP_MS = parseNonNegativeInt(
  process.env.HELM_RECOVERY_SWEEP_MS,
  3 * 60 * 1000,
);
// A helm release must be pending continuously for longer than this before the
// recovery sweeper treats it as an orphaned wedge. Set > the helm `--wait` upgrade
// timeout (10m) so a legitimately in-progress install/upgrade is never recovered.
const HELM_RECOVERY_STALE_MS = parseNonNegativeInt(
  process.env.HELM_RECOVERY_STALE_MS,
  15 * 60 * 1000,
);

// One shared edge ingress carries the api host (/g/<id>/* gateway-local public
// routes) and the preview host (/g/<id>/*). The fleet controller owns its .spec.rules; the
// umbrella chart publishes the static base routes via the EDGE_ROUTES_CONFIGMAP
// ConfigMap and owns only the Ingress object + metadata.
const GATEWAY_EDGE_INGRESS_NAME =
  process.env.GATEWAY_EDGE_INGRESS_NAME ?? "octogee-edge-ingress";
const GATEWAY_EDGE_INGRESS_HOST = process.env.GATEWAY_EDGE_INGRESS_HOST;
const PREVIEW_INGRESS_HOST = process.env.PREVIEW_INGRESS_HOST;
const EDGE_ROUTES_CONFIGMAP =
  process.env.EDGE_ROUTES_CONFIGMAP ?? "octogee-edge-routes";
const EDGE_INGRESS_FIELD_MANAGER = "cowboy-fleet-ingress";

const GATEWAY_EDGE_PORT = 3001;
const PREVIEW_PORT = 9080;

function createGatewayPersistentVolumeClaimDeleter(
  kubeOps: KubeOps,
): (gatewayId: string) => Promise<void> {
  return async (gatewayId) => {
    await kubeOps.deletePersistentVolumeClaim({
      namespace: NAMESPACE,
      name: `octogee-gateway-${gatewayId}-data`,
    });
  };
}

function createGatewayDeploymentRestarter(
  store: PlatformStateStore,
  runKubectl: KubectlSubprocess,
  logFn: (msg: string) => void,
): (revisionId: string) => Promise<void> {
  return async gatewayId => {
    await restartGatewayDeployment({store,namespace:NAMESPACE,runKubectl},gatewayId);
    logFn(`[glm-controller] deployment restart completed gateway=${gatewayId}`);
  };
}

interface ControllerDeps {
  store: PlatformStateStore;
  helm: HelmRunner;
  kubeOps?: KubeOps;
  modelKeySourceIssuer?: GatewayModelKeySourceIssuer;
  modelKeySecretEnsurer?: GatewayModelKeySecretEnsurer;
  restartGatewayDeployment?: (revisionId: string) => Promise<void>;
  handlers: OperationHandlers;
  heldNativeReturnRepairAvailable?: boolean;
  sharedHeldReturnMaintenance?: SharedHeldReturnMaintenanceAdmin;
  assertCompensatingNativeReturnClaimable?: CompensatingNativeReturnClaimGate;
  observeHeldNativeStoppedOriginal?: HeldNativeOfflineSourceBackend["observeStoppedOriginal"];
  observeHeldNativeOriginalRestart?: HeldNativeOfflineSourceBackend["observeOriginalRestart"];
  requestNativeReturnSourceRecovery?: ReturnType<typeof createNativeReturnSourceRecoveryOwner>["request"];
  log: (msg: string) => void;
  syncFleetIngress?: (
    gateways: ReadonlyArray<{ gatewayId: string }>,
    signal?: AbortSignal,
  ) => Promise<void>;

  convergeGateways?: (gatewayIds?: readonly string[], signal?: AbortSignal) => Promise<void>;

  reconcileRetryMs?: number;

  reconcileSafetyRefreshMs?: number;

  chartFingerprint?: string;

  ensureGatewayAuthSecret: AuthSecretEnsurer["ensureAuthSecret"];

  startDisruptionObserver?: () => ControllerStopper;
}

function deploymentNameForInstance(gatewayId: string): string {
  return `octogee-gateway-${gatewayId}`;
}

function gatewayServiceInternalUrl(gatewayId: string): string {
  return `http://${deploymentNameForInstance(gatewayId)}.${NAMESPACE}.svc.cluster.local:18789`;
}

export function gatewayComputeProjectId(env: Record<string, string | undefined> = process.env): string {
  const project = env.GATEWAY_COMPUTE_PROJECT_ID?.trim() || env.GKE_WORKLOAD_IDENTITY_PROJECT?.trim();
  if (!project) throw new Error("GATEWAY_COMPUTE_PROJECT_ID (or GKE_WORKLOAD_IDENTITY_PROJECT) is required: gateway VMs live in the cluster's VPC project");
  return project;
}

function createGatewayComputeClient(store: PlatformStateStore, logFn: (msg: string) => void) {
  return createGatewayVmClient({
    projectId: gatewayComputeProjectId(),
    journalHomeResize: (input, action) => runNormalFleetMutation(store, {
      actor: "cowboy", forced: false, what: "expand-builder-home", why: "Apply the sizing profile home allowance", target: { ownerUid: input.ownerUid, disk: input.home.name, zone: input.home.zone, projectId: input.home.projectId }, preActionStatus: { diskId: input.home.id, sizeGb: input.home.sizeGb }, mutation: { sizeGb: input.sizeGb }, action,
    }),
    journalMachineType: (input, action) => runNormalFleetMutation(store, {
      actor: "cowboy", forced: false, what: "resize-builder-computer", why: "Apply the sizing profile capacity before starting its parked VM", target: { instanceName: input.instanceName, zone: input.zone, projectId: gatewayComputeProjectId() }, preActionStatus: {}, mutation: { machineType: input.machineType }, action,
    }),
    journalProvisioningModel: (input, action) => runNormalFleetMutation(store, {
      actor: "cowboy", forced: false, what: "reprovision-builder-computer", why: "Select the provisioning model before starting the stopped VM", target: { instanceName: input.instanceName, zone: input.zone, projectId: gatewayComputeProjectId() }, preActionStatus: {}, mutation: { provisioningModel: input.provisioningModel }, action,
    }),
    log: logFn,
    wait: (ms) => new Promise((r) => setTimeout(r, ms)),
    now: () => Date.now(),
    request: async ({ url, method, body }) => {
      const auth = new GoogleAuth({ scopes: ["https://www.googleapis.com/auth/cloud-platform"] });
      const client = await auth.getClient();
      const res = await client.request<unknown>({ url, method, ...(body === undefined ? {} : { data: body }) });
      return { status: res.status, data: res.data };
    },
  });
}

function observeEphemeralNodeWithCompute(store: PlatformStateStore, log: (message: string) => void): ObserveEphemeralNodeExclusion {
  const auth = new GoogleAuth({ scopes: ["https://www.googleapis.com/auth/logging.read"] });
  return (identity, window) => ephemeralComputeWriterExcluded(gatewayComputeProjectId(), createGatewayComputeClient(store, log), identity,
    (instance) => readComputeInstanceTermination(async ({ url, method, body }) => {
      const client = await auth.getClient();
      const result = await client.request<unknown>({ url, method, data: body, timeout: 5_000 });
      return { status: result.status, data: result.data };
    }, instance, window));
}

async function isVmGateway(state: GatewayRuntimeReader, gatewayId: string): Promise<boolean> {
  const runtime = await state.fleetRegistry.get(gatewayId);
  return runtime !== null && resolveGatewayRuntime(runtime.runtime) === "gce-vm";
}

async function readGatewayVmAddress(state: GatewayRuntimeReader, gatewayId: string) {
  return gatewayVmAddress(await state.fleetRegistry.get(gatewayId));
}

async function readDesiredRoot(state: GatewayRootReader, gatewayId: string) {
  const root = await state.gateways.roots.get(gatewayId);
  if (root === null) return null;
  const { revision: _revision, ...record } = root;
  return projectGatewayDesiredRootForGateway(record, gatewayId);
}

async function isServingRuntime(state: GatewayRuntimeReader, gatewayId: string): Promise<boolean> {
  return (await state.fleetRegistry.get(gatewayId))?.lifecycle === "serving";
}

export function versionFromImageTag(imageTag: string | undefined): string {
  if (!imageTag) return "unknown";
  const [reference] = imageTag.split("@", 1);
  return reference;
}

function parseNonNegativeInt(raw: string | undefined, fallback: number): number {
  if (raw == null || raw.trim() === "") return fallback;
  const parsed = Number.parseInt(raw, 10);
  return Number.isFinite(parsed) && parsed >= 0 ? parsed : fallback;
}

export async function publishPlatformGatewayReady(
  store: PlatformStateStore,
  input: {
    gatewayId: string;
    imageTag?: string;
    now: number;
  },
): Promise<void> {
  await store.transaction({ label: "add-gateway.publish-ready" }, async (tx) => {
    const runtime = await tx.fleetRegistry.get(input.gatewayId);
    if (runtime === null) {
      throw new Error(
        `cannot publish readiness: glmGateways/${input.gatewayId} is not the gateway's runtime doc`,
      );
    }
    const existing: Partial<FleetRegistryRecord["heartbeat"]> = runtime.heartbeat ?? {};
    await tx.fleetRegistry.patch(input.gatewayId, {
      lifecycle: "serving",
      heartbeat: {
        ...existing,
        status: "ready",
        version: versionFromImageTag(input.imageTag),
        internalUrl: gatewayServiceInternalUrl(input.gatewayId),
        startedAt: typeof existing.startedAt === "number" ? existing.startedAt : input.now,
        mountedCustomers: Array.isArray(existing.mountedCustomers) ? existing.mountedCustomers : [],
        ...("lastError" in existing ? {} : { lastError: null }),
      } as FleetRegistryRecord["heartbeat"],
    }, { revision: runtime.revision });
  });
}

async function readGatewayHeartbeat(
  state: GatewayRuntimeReader,
  gatewayId: string,
): Promise<{ lastHeartbeatAt: number; version?: string | null } | null> {
  const runtime = await state.fleetRegistry.get(gatewayId);
  return runtime === null ? null : readHeartbeatLiveness(runtime as unknown as Record<string, unknown>);
}

async function syncGatewayModelKeySecrets(
  deps: ControllerDeps,
  gateways: readonly DurableGateway[],
  signal?: AbortSignal,
): Promise<Set<string>> {
  const ensurer = deps.modelKeySecretEnsurer;
  const changedBrokerGateways = new Set<string>();
  if (!ensurer) return changedBrokerGateways;

  for (const gateway of gateways) {
    if (signal?.aborted) return changedBrokerGateways;
    if (!(await gatewayDesiredRootPresent(deps.store, gateway.gatewayId))) continue;
    if (signal?.aborted) return changedBrokerGateways;
    const gatewayClass =
      gateway.desiredStatus === "retired" ? "shared" : gateway.gatewayClass;
    try {
      const result = await ensurer.syncGatewayModelKeySecret({
        namespace: NAMESPACE,
        gatewayId: gateway.gatewayId,
        gatewayClass,
      });
      if (
        result.changed &&
        gatewayClass === "isolated" &&
        gateway.desiredStatus === "running"
      ) {
        changedBrokerGateways.add(gateway.gatewayId);
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      throw new Error(`(source=model-key-secret) ${gateway.gatewayId}: ${message}`);
    }
  }

  return changedBrokerGateways;
}

async function syncGatewayModelKeySources(
  deps: ControllerDeps,
  gateways: readonly DurableGateway[],
  signal?: AbortSignal,
): Promise<void> {
  const issuer = deps.modelKeySourceIssuer;
  if (!issuer) return;

  for (const gateway of gateways) {
    if (signal?.aborted) return;
    if (!(await gatewayDesiredRootPresent(deps.store, gateway.gatewayId))) continue;
    if (signal?.aborted) return;
    const gatewayClass = gateway.gatewayClass;
    try {
      await issuer.syncGatewayModelKeySource({
        gatewayId: gateway.gatewayId,
        gatewayClass,
        desiredStatus: gateway.desiredStatus,
        ownerUid: gateway.ownerUid ?? undefined,
      });
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      throw new Error(`(source=model-key-source) ${gateway.gatewayId}: ${message}`);
    }
  }
}

async function restartGatewayDeploymentsForModelKeyChanges(
  deps: ControllerDeps,
  gateways: readonly DurableGateway[],
  changedGatewayIds: Set<string>,
  signal?: AbortSignal,
): Promise<void> {
  if (!deps.restartGatewayDeployment || changedGatewayIds.size === 0) return;
  const roots = new Map(gateways.map((gateway) => [gateway.gatewayId, gateway]));
  for (const gatewayId of changedGatewayIds) {
    if (signal?.aborted) return;
    const root = roots.get(gatewayId);
    if (!root || root.liveRelease == null) {
      deps.log(
        `[glm-controller] model-key secret changed for ${gatewayId}, but no realization exists yet`,
      );
      continue;
    }
    if (!(await gatewayDesiredRootPresent(deps.store, gatewayId))) continue;
    if (signal?.aborted) return;
    try {
      await deps.restartGatewayDeployment(gatewayId);
    } catch (err) {
      const message = err instanceof Error ? err.message : String(err);
      throw new Error(`(source=model-key-secret) ${gatewayId}: rollout restart failed: ${message}`);
    }
  }
}

async function gatewayDesiredRootPresent(state: GatewayRootReader, gatewayId: string): Promise<boolean> {
  const root = await readDesiredRoot(state, gatewayId);
  return root !== null && (root as GatewayRootFields).runtimeRestartFence === undefined;
}

async function gatewayRuntimeMutationAllowed(store: PlatformStateStore, gatewayId: string): Promise<boolean> {
  return withGatewayRuntimeMutation(store, gatewayId, async transaction => {
    const authorization = await readGatewayAuthorizationInStore(transaction, gatewayId);
    if (!authorization) return false;
    if (!gatewayId.startsWith("shared-")) return true;
    const moves = await transaction.journal.operations.listByKind("migrate-user", ["pending", "running"]);
    return !moves.some(({ id, kind, status, input }) => {
      const operation = { id, kind, status, input };
      return activeAutomaticSharedRebuild(operation) && fleetOperationLockResources(operation).has(gatewayId);
    });
  });
}

async function syncFleetIngressIfConfigured(
  deps: ControllerDeps,
  signal?: AbortSignal,
): Promise<void> {
  const syncFleetIngress = deps.syncFleetIngress;
  if (!syncFleetIngress || signal?.aborted) return;
  try {
    const gateways = await readDurableServingFleetGateways(deps.store);
    if (signal?.aborted) return;
    await (signal ? syncFleetIngress(gateways, signal) : syncFleetIngress(gateways));
  } catch (err) {
    if (signal?.aborted) return;
    const message = err instanceof Error ? err.message : String(err);
    throw new Error(`(source=fleet-ingress) ${message}`);
  }
}

interface DurableRuntimeState {
  gateways: DurableGateway[];
  runtimeDocs: ConvergingGatewayRuntime[];
  invalidRootIds: string[];
  strayGlmDocs: StrayGlmDoc[];
}

interface StrayGlmDoc {
  id: string;
  remedy: string;
}

function collectDurableRuntimeRoots(stored: Iterable<Stored<GatewayRoot>>): {
  gateways: DurableGateway[];
  invalidRootIds: string[];
} {
  const gateways: DurableGateway[] = [];
  const invalidRootIds: string[] = [];
  for (const { revision: _revision, ...root } of stored) {
    const authorization = gatewayAuthorizationFromRootDocument(root, root.gatewayId);
    if (authorization) {
      gateways.push(authorization.gateway as DurableGateway);
    } else {
      invalidRootIds.push(root.gatewayId);
    }
  }
  return { gateways, invalidRootIds };
}

function strayGlmDocRemedy(gatewayId: string, fields: readonly string[]): string {
  return `not a runtime doc of a durable gateway, fields: ${fields.join(", ") || "none"}; delete ${GLM_GATEWAYS_COLLECTION}/${gatewayId}`;
}

async function classifyFleetRegistryInventory(
  store: PlatformStateStore,
  inventory: FleetRegistryInventory,
  gateways: readonly DurableGateway[],
): Promise<{
  runtimeDocs: ConvergingGatewayRuntime[];
  strayGlmDocs: StrayGlmDoc[];
}> {
  const gatewayIds = new Set(gateways.map((gateway) => gateway.gatewayId));
  const runtimeDocs: ConvergingGatewayRuntime[] = [];
  const strayGlmDocs: StrayGlmDoc[] = inventory.foreign.map(({ gatewayId, fields }) => ({
    id: gatewayId,
    remedy: strayGlmDocRemedy(gatewayId, fields),
  }));
  for (const { revision: _revision, ...record } of inventory.records) {
    const runtime: ConvergingGatewayRuntime = { docKind: "runtime", ...record };
    if (gatewayIds.has(record.gatewayId)) {
      runtimeDocs.push(runtime);
    } else if (!await isDeletionOwnedBuilderCustody(store, record, _revision)) {
      strayGlmDocs.push({ id: record.gatewayId, remedy: strayGlmDocRemedy(record.gatewayId, Object.keys(runtime).sort()) });
    }
  }
  return { runtimeDocs, strayGlmDocs };
}

async function readDurableRuntimeGateways(store: PlatformStateStore): Promise<DurableRuntimeState> {
  const [roots, inventory] = await Promise.all([store.gateways.roots.list(), store.fleetRegistry.inventory()]);
  const durable = collectDurableRuntimeRoots(roots);
  return { ...durable, ...await classifyFleetRegistryInventory(store, inventory, durable.gateways) };
}

export async function readTargetedDurableRuntimeGateways(
  store: PlatformStateStore,
  gatewayIds: readonly string[],
): Promise<DurableRuntimeState> {
  const ids = [...new Set(gatewayIds)];
  if (ids.length === 0) {
    return { gateways: [], runtimeDocs: [], invalidRootIds: [], strayGlmDocs: [] };
  }
  const [roots, inventory] = await Promise.all([store.gateways.roots.getMany(ids), store.fleetRegistry.inventory(ids)]);
  const durable = collectDurableRuntimeRoots(roots.values());
  return { ...durable, ...await classifyFleetRegistryInventory(store, inventory, durable.gateways) };
}

function assertDurableRuntimeState(state: DurableRuntimeState): void {
  if (state.invalidRootIds.length > 0) {
    throw new Error(
      `invalid durable root document(s): ${state.invalidRootIds.slice().sort().join(", ")}; refusing fleet mutation`,
    );
  }
  if (state.strayGlmDocs.length > 0) {
    const listed = state.strayGlmDocs
      .slice()
      .sort((a, b) => a.id.localeCompare(b.id))
      .map((doc) => `${doc.id} (${doc.remedy})`)
      .join(", ");
    throw new Error(`stray glmGateway document(s): ${listed}; refusing fleet mutation`);
  }
}

async function readDurableServingFleetGateways(store: PlatformStateStore): Promise<FleetGateway[]> {
  const state = await readDurableRuntimeGateways(store);
  assertDurableRuntimeState(state);
  return state.gateways
    .filter((gateway) => gateway.desiredStatus !== "retired")
    .map((gateway) => ({ gatewayId: gateway.gatewayId }));
}

async function syncDurableRuntimeDependencies(
  deps: ControllerDeps,
  gateways: readonly DurableGateway[],
  signal?: AbortSignal,
): Promise<void> {
  if (signal?.aborted) return;
  await syncGatewayModelKeySources(deps, gateways, signal);
  if (signal?.aborted) return;
  const changedModelKeyGateways = await syncGatewayModelKeySecrets(deps, gateways, signal);
  if (signal?.aborted) return;
  await restartGatewayDeploymentsForModelKeyChanges(deps, gateways, changedModelKeyGateways, signal);
}

type VmRuntimeIdentity = Pick<FleetRegistryRecord, "runtime" | "vm" | "vmImages">;
type ConvergingGatewayRuntime = GatewayRuntimeDoc & VmRuntimeIdentity & Pick<FleetRegistryRecord, "vmHome">;

type ResolveHobbyCheckpointPod = (input: {
  store: PlatformStateStore;
  gateway: DurableGateway;
  artifact: ReleasePayload;
}) => Promise<HobbyCheckpointPod | undefined>;

interface GatewayConvergencePassDeps {
  store: PlatformStateStore;
  resolveHobbyCheckpointPod?: ResolveHobbyCheckpointPod;
  requiresInitialGatewayRelease?: RequiresInitialGatewayRelease;
  retirementUninstallPolicy?: GatewayRetirementUninstallPolicy;
  assertVmPauseNotPending?: (gatewayId: string, ownerUid?: string) => void;
  pauseVm?: (gatewayId: string, ownerUid?: string) => Promise<void>;
  resumeVm?: VmGatewayRuntime["resumeVm"];
  helm: HelmRunner;
  kubeOps: KubeOps;
  chartFingerprint: string;
  prepareGatewayConfig: <T extends GatewayMutableConfig & { gatewayId: string }>(
    config: T,
  ) => Promise<T>;
  readRebuildTargetHealth?: SurgeUserHandoffDeps["readPodHealth"];
  reconcileSurgeHandoff: (input: {
    gatewayId: string;
    desiredImageTag: string;
    requiresUserMigration: boolean;
    isolatedGateway: boolean;
    resumingIsolatedPod?: boolean;
    ownerlessOperatorPrewarm: boolean;
    recoverSharedPodAfter?: number;
  }) => Promise<SurgeUserHandoffResult>;
  ensureIsolatedPodHome: (input: { gatewayId: string; homeSizeGiB: number; served: boolean }) => Promise<void>;
  log: (msg: string) => void;
}

function isIsolatedGateway(gateway: DurableGateway): boolean {
  return gateway.gatewayClass === "isolated" &&
    gateway.allocation?.kind === "disposable-builder";
}

function isInitialIsolatedPrelaunch(gateway: DurableGateway): boolean {
  return isIsolatedGateway(gateway) && gateway.liveRelease === null;
}

export async function shouldReconcileDisposablePrelaunch(
  store: PlatformStateStore,
  gateway: DurableGateway | null,
): Promise<boolean> {
  if (gateway === null) return false;
  if (isInitialIsolatedPrelaunch(gateway)) return true;
  if (gateway.liveRelease === null || gateway.liveRelease > gateway.desiredRelease ||
    !(await isolatedPrelaunchReserved({ reader: store, gateway }))) return false;
  const runtime = await store.fleetRegistry.get(gateway.gatewayId);
  return runtime?.runtime === "gce-vm" &&
    (gateway.liveRelease !== gateway.desiredRelease || runtime.lifecycle === "provisioning");
}

function runtimeReportsDesiredBuild(
  runtime: ConvergingGatewayRuntime | undefined,
  desiredImageTag: string,
  allowBooting = false,
): boolean {
  if (!runtime) return false;
  return (
    (runtime.heartbeat.status === "ready" ||
      (allowBooting && runtime.heartbeat.status === "booting")) &&
    gatewayHeartbeatMatchesImageTag(runtime.heartbeat.version, desiredImageTag)
  );
}

function reportsDesiredBuildOrVerifiedInitialPrelaunch(input: {
  runtime: ConvergingGatewayRuntime | undefined;
  desiredImageTag: string;
  gateway: DurableGateway;
  handoffReady: boolean;
}): boolean {
  const { runtime, desiredImageTag, gateway, handoffReady } = input;
  const initialDisposablePrelaunch = isInitialIsolatedPrelaunch(gateway);
  return runtimeReportsDesiredBuild(runtime, desiredImageTag, initialDisposablePrelaunch) || (
    initialDisposablePrelaunch && handoffReady
  );
}

function isResumingIsolatedPod(gateway: DurableGateway, runtime?: ConvergingGatewayRuntime): boolean {
  return isIsolatedGateway(gateway) && gateway.desiredStatus === "running" &&
    gateway.liveRelease === gateway.desiredRelease && runtime?.runtime === "cluster" &&
    runtime.lifecycle === "provisioning";
}

function reconcileGatewaySurgeHandoff(input: {
  passDeps: Pick<GatewayConvergencePassDeps, "reconcileSurgeHandoff" | "requiresInitialGatewayRelease">;
  gateway: DurableGateway;
  runtime: ConvergingGatewayRuntime | undefined;
  desiredImage: { imageRepository: string; imageTag: string };
  readyImageTag: string;
  pendingArtifact: ReleasePayload | null;
  helmObserved: ObservedHelmInstance | null;
  prelaunchRefresh: boolean;
  hobbyCheckpoint?: HobbyCheckpointPod;
}): Promise<SurgeUserHandoffResult> {
  const {
    passDeps,
    gateway,
    desiredImage,
    pendingArtifact,
    helmObserved,
  } = input;
  const supersedingImageTag = initialGatewayReleasePending(gateway, passDeps.requiresInitialGatewayRelease)
    ? undefined : supersedingGatewayImageTag({
    gateway,
    desiredImage,
    pendingArtifact,
    observedImage: helmObserved?.imageRepository && helmObserved.imageTag
      ? { imageRepository: helmObserved.imageRepository, imageTag: helmObserved.imageTag }
      : null,
  });
  const recoverSharedPodAfter = expiredServingSharedHeartbeat(gateway, input.runtime);
  return passDeps.reconcileSurgeHandoff({
    gatewayId: gateway.gatewayId,
    desiredImageTag: input.readyImageTag,
    requiresUserMigration: !input.prelaunchRefresh && requiresSurgeUserMigration(gateway),
    isolatedGateway: isIsolatedGateway(gateway) || (gateway.gatewayClass === "isolated" && input.hobbyCheckpoint?.slotId === gateway.gatewayId),
    ...(isResumingIsolatedPod(gateway, input.runtime) ? { resumingIsolatedPod: true } : {}),
    ...(input.hobbyCheckpoint?.mode === "cold" ? { desiredCheckpointRelease: gateway.desiredRelease } : {}),
    ownerlessOperatorPrewarm: false,
    ...(recoverSharedPodAfter === undefined ? {} : { recoverSharedPodAfter }),
    ...(supersedingImageTag ? { supersedingImageTag } : {}),
  });
}

function expiredServingSharedHeartbeat(gateway: DurableGateway, runtime: ConvergingGatewayRuntime | undefined): number | undefined {
  if (gateway.gatewayClass !== "shared" || (gateway.desiredStatus !== "running" && gateway.desiredStatus !== "draining") ||
      gateway.liveRelease !== gateway.desiredRelease || runtime?.lifecycle !== "serving") return undefined;
  const observedAt = runtime.heartbeat?.lastHeartbeatAt;
  return typeof observedAt === "number" && Date.now() - observedAt > GATEWAY_UNREACHABLE_AFTER_MS ? observedAt : undefined;
}

function gatewayNeedsLiveVerification(gateway: DurableGateway, runtime: ConvergingGatewayRuntime | undefined): boolean {
  if (gateway.desiredStatus === "running") return true;
  return gateway.desiredStatus === "draining" &&
    (gateway.liveRelease !== gateway.desiredRelease || runtime?.lifecycle !== "serving" ||
     expiredServingSharedHeartbeat(gateway, runtime) !== undefined);
}

function requiresSignedVmReadiness(
  gateway: DurableGateway, runtime: VmRuntimeIdentity | null | undefined, artifact: ReleasePayload,
): boolean {
  return runtime?.runtime === "gce-vm" && gateway.liveRelease !== null && hasCompleteGuestRelease(artifact);
}

function expectedReadyImageTag(
  gateway: DurableGateway, runtime: VmRuntimeIdentity | null | undefined, artifact: ReleasePayload,
): string | null {
  const image = gatewayImageFor(gateway, artifact);
  if (!requiresSignedVmReadiness(gateway, runtime, artifact)) return image.imageTag;
  const sample = runtime?.vmImages;
  if (!runtime?.vm?.instanceId || !isGatewayVmImageObservation(sample) ||
    !guestReleaseInstalled(artifact, runtime.vm.instanceId, sample, runtime.vm.startedAt ?? 0)) return null;
  const reference = sample.containers.find(container => container.name === "gateway")!.imageReference;
  const prefix = `${image.imageRepository}:`;
  return reference.startsWith(prefix) ? reference.slice(prefix.length) : image.imageTag;
}

function matchesReadyVm(
  gatewayId: string,
  runtime: VmRuntimeIdentity | null | undefined,
  observed: SurgeReadyFleetState,
  desiredImageTag: string,
): boolean {
  if (runtime?.runtime !== "gce-vm") return false;
  const endpoint = endpointFromVm(gatewayId, runtime.vm);
  return endpoint !== null && endpoint.uid === observed.endpoint.uid && endpoint.name === observed.endpoint.name &&
    endpoint.podIP === observed.endpoint.podIP && observed.state.status === "ready" &&
    gatewayHeartbeatMatchesImageTag(observed.state.version, desiredImageTag);
}

function readyVmFromHandoff(
  gateway: DurableGateway,
  runtime: ConvergingGatewayRuntime | undefined,
  handoff: SurgeUserHandoffResult,
  desiredImageTag: string,
): ReadyVmObservation | undefined {
  if (!handoff.ready || !handoff.readyFleetState ||
      !matchesReadyVm(gateway.gatewayId, runtime, handoff.readyFleetState, desiredImageTag)) return undefined;
  if (runtime?.lifecycle === "serving" && gateway.liveRelease === gateway.desiredRelease &&
      runtimeReportsDesiredBuild(runtime, desiredImageTag)) return undefined;
  return { ...handoff.readyFleetState, vmStartedAt: runtime?.vm?.startedAt };
}

async function restoredRebuildReadyVm(
  readHealth: GatewayConvergencePassDeps["readRebuildTargetHealth"],
  gateway: DurableGateway,
  runtime: ConvergingGatewayRuntime,
  artifact: ReleasePayload,
): Promise<ReadyVmObservation | undefined> {
  if (!readHealth || gateway.liveRelease !== gateway.desiredRelease) return undefined;
  const endpoint = endpointFromVm(gateway.gatewayId, runtime.vm);
  const imageTag = expectedReadyImageTag(gateway, runtime, artifact);
  if (!endpoint || !imageTag) return undefined;
  const health = await readHealth({ ...endpoint, ready: false }, gateway.gatewayId);
  if (!health?.signedFleetState || health.status !== "ready" || !health.handoffReleased || !health.publicReady || health.prelaunchState !== "serving" ||
      health.signedFleetState.users.length !== 1 || health.signedFleetState.users[0] !== gateway.builderSlug) return undefined;
  const witness = { endpoint, state: health.signedFleetState };
  if (!matchesReadyVm(gateway.gatewayId, runtime, witness, imageTag)) return undefined;
  return { ...witness, vmStartedAt: runtime.vm?.startedAt };
}

type GatewayConvergenceRefinement = {
  passDeps: Pick<GatewayConvergencePassDeps, "store" | "reconcileSurgeHandoff" | "requiresInitialGatewayRelease" | "readRebuildTargetHealth">;
  gateway: DurableGateway;
  artifact: ReleasePayload | null;
  pendingArtifact?: ReleasePayload | null;
  runtime: ConvergingGatewayRuntime | undefined;
  helmObserved: ObservedHelmInstance | null;
  desiredChartFingerprint?: string;
  desiredDeploymentIntentFingerprint?: string;
  desiredOpts?: Pick<GatewayUpsertOpts, "hobbyCheckpoint"> | null;
  action: GatewayConvergenceAction;
};

export async function refineGatewayConvergenceAction(input: GatewayConvergenceRefinement): Promise<GatewayConvergenceAction> {
  const { gateway, runtime, artifact, action, passDeps } = input;
  if (gateway.desiredStatus === "retired" && hasRebuildRetirementCustody(runtime)) return { kind: "steady" };
  if (!artifact || ![action.kind === "steady", gatewayNeedsLiveVerification(gateway, runtime)].every(Boolean)) return action;
  const candidate = readDurableRebuildCandidateHome(runtime);
  if (candidate?.phase === "preparing") {
    return gateway.liveRelease === null ? { kind: "mark-rebuild-installed" } : { kind: "steady" };
  }
  if (candidate?.phase === "promoted" && runtime?.lifecycle === "provisioning") {
    const vmReady = await restoredRebuildReadyVm(passDeps.readRebuildTargetHealth, gateway, runtime, artifact);
    return vmReady ? { kind: "mark-live", vmReady } : { kind: "steady" };
  }
  return refineServingGatewayConvergence(input, artifact);
}

async function refineServingGatewayConvergence(input: GatewayConvergenceRefinement, artifact: ReleasePayload): Promise<GatewayConvergenceAction> {
  const {
    passDeps,
    gateway,
    pendingArtifact = null,
    runtime,
    helmObserved,
    desiredChartFingerprint,
    desiredDeploymentIntentFingerprint,
    action,
  } = input;
  if (!(await gatewayDesiredRootPresent(passDeps.store, gateway.gatewayId))) {
    return { kind: "steady" };
  }
  const desiredImage = gatewayImageFor(gateway, artifact);
  const readyImageTag = expectedReadyImageTag(gateway, runtime, artifact);
  if (readyImageTag === null) return action;
  const prelaunchRefresh = await readIsolatedPrelaunchRefresh({
    reader: passDeps.store, gateway, runtime, image: desiredImage, observedImage: helmObserved,
  });
  const handoff = await reconcileGatewaySurgeHandoff({
    passDeps,
    gateway,
    runtime,
    desiredImage,
    readyImageTag,
    pendingArtifact,
    helmObserved,
    prelaunchRefresh,
    hobbyCheckpoint: input.desiredOpts?.hobbyCheckpoint,
  });
  if (prelaunchRefresh && handoff.prelaunchHeld) {
    return { kind: "mark-live", prelaunchRefresh: true };
  }
  const vmReady = readyVmFromHandoff(gateway, runtime, handoff, readyImageTag);
  if (vmReady) return { kind: "mark-live", vmReady };
  const legacyReadinessAllowed = !requiresSignedVmReadiness(gateway, runtime, artifact);
  const desiredBuildReported = reportsDesiredBuildOrVerifiedInitialPrelaunch({
    runtime,
    desiredImageTag: readyImageTag,
    gateway,
    handoffReady: handoff.ready,
  });
  const deploymentReady = [legacyReadinessAllowed, handoff.ready, desiredBuildReported].every(Boolean);
  if (deploymentReady && runtime?.lifecycle !== "serving") {
    return { kind: "mark-live" };
  }
  return planGatewayConvergence({
    gateway,
    artifact,
    helm: helmObserved,
    desiredChartFingerprint,
    desiredDeploymentIntentFingerprint,
    deploymentReady,
  });
}

const GATEWAY_CONVERGENCE_CONCURRENCY = 4;

export async function runGatewayConvergencePass(
  passDeps: GatewayConvergencePassDeps,
  gatewayIds?: readonly string[],
): Promise<void> {
  const { store, helm, log } = passDeps;
  const state = gatewayIds
    ? await readTargetedDurableRuntimeGateways(store, gatewayIds)
    : await readDurableRuntimeGateways(store);
  assertDurableRuntimeState(state);
  const runtimeById = new Map(state.runtimeDocs.map((doc) => [doc.gatewayId, doc]));
  const failures: string[] = [];
  const selected = gatewayIds ? new Set(gatewayIds) : null;
  const gateways = selected
    ? state.gateways.filter((gateway) => selected.has(gateway.gatewayId))
    : state.gateways;
  const instances = await readGatewayConvergenceInstances(
    helm,
    NAMESPACE,
    selected ? gateways.map((gateway) => gateway.gatewayId) : undefined,
  );
  const priority = (gateway: DurableGateway): number => {
    const runtime = runtimeById.get(gateway.gatewayId);
    if (gatewayNeedsLiveVerification(gateway, runtime) &&
      (gateway.liveRelease !== gateway.desiredRelease || runtime?.lifecycle !== "serving") &&
      runtime?.heartbeat?.status === "ready") return 0;
    return instances[gateway.gatewayId] ? 2 : 1;
  };
  const pending = [...gateways].sort((a, b) => priority(a) - priority(b))[Symbol.iterator]();
  await Promise.all(Array.from({ length: Math.min(GATEWAY_CONVERGENCE_CONCURRENCY, gateways.length) }, async () => {
    for (const gateway of pending) {
      try {
        await convergeOneGateway(passDeps, gateway, instances, runtimeById);
      } catch (err) {
        if (err instanceof VmPausePendingError) {
          requestGatewayRecheck(gateway.gatewayId);
          continue;
        }
        if (err instanceof FinalHomeCheckpointPendingError || err instanceof VmCreationPendingError) continue;
        const message = err instanceof Error ? err.message : String(err);
        if (err instanceof SurgeAssignmentBusyError) {
          log(`[converge-gateway] ${gateway.gatewayId} deferred: ${message}`);
          continue;
        }
        failures.push(`${gateway.gatewayId}: ${message}`);
        log(`[converge-gateway] ⚠ ${gateway.gatewayId}: ${message}`);
      }
    }
  }));
  if (failures.length > 0) {
    throw new Error(`(source=converge-gateway) ${failures.join("; ")}`);
  }
}

export async function readGatewayConvergenceInstances(
  helm: Pick<HelmRunner, "readDeployedInstance" | "readDeployedInstances">,
  namespace: string,
  gatewayIds?: readonly string[],
): Promise<HelmInstancesMap> {
  if (!gatewayIds) return helm.readDeployedInstances({ namespace });
  const entries: Array<[string, HelmInstancesMap[string]]> = [];
  for (const gatewayId of gatewayIds) {
    const instance = await helm.readDeployedInstance({ namespace, gatewayId });
    if (instance) entries.push([gatewayId, instance]);
  }
  return Object.fromEntries(entries);
}

async function convergeOneGateway(
  passDeps: GatewayConvergencePassDeps,
  gateway: DurableGateway,
  instances: HelmInstancesMap,
  runtimeById: Map<string, ConvergingGatewayRuntime>,
): Promise<void> {
  passDeps.assertVmPauseNotPending?.(gateway.gatewayId, gateway.ownerUid ?? undefined);
  if (isIsolatedGateway(gateway) && gateway.liveRelease !== null && gateway.liveRelease < gateway.desiredRelease) {
    const recovery = await readUserActivationRollRecoveryCustody({ state: passDeps.store, gatewayId: gateway.gatewayId });
    if (recovery && hasUserActivationTargetRollback(recovery.operation, recovery.recovery)) {
      passDeps.log(`[converge-gateway] ${gateway.gatewayId} retained target rollout while source recovery ${recovery.recovery.operationId} owns custody`);
      return;
    }
  }
  await convergeAvailableGateway(passDeps, gateway, instances, runtimeById);
}

async function convergeAvailableGateway(
  passDeps: GatewayConvergencePassDeps,
  gateway: DurableGateway,
  instances: HelmInstancesMap,
  runtimeById: Map<string, ConvergingGatewayRuntime>,
): Promise<void> {
  const { store } = passDeps;
  const instance = instances[gateway.gatewayId];
  const helmObserved = observedHelmInstance(instance);
  const artifact =
    gateway.desiredStatus === "retired"
      ? null
      : await readGatewayArtifactInStore(store, gateway.gatewayId, gateway.desiredRelease);
  const pendingArtifact = await readPendingGatewayArtifact(store, gateway, artifact);
  const runtime = runtimeById.get(gateway.gatewayId);
  const now = Date.now();
  if (await scheduleRebuildSourceRetirement(store, gateway, runtime ?? null, now) ||
      await scheduleExpiredRebuildCandidateRetirement(store, gateway, runtime ?? null, now)) return;
  const desiredIntent = await prepareDesiredGatewayIntent({
    passDeps,
    gateway,
    artifact,
    instance,
  });
  const desiredOpts = desiredIntent?.opts ?? null;
  const liveAdmission = await beginLiveStandbyAdmission(passDeps, { gateway, artifact, runtime, desiredOpts });
  if (liveAdmission === "deferred") return;
  const desiredChartFingerprint = desiredOpts?.chartFingerprint;
  const desiredDeploymentIntentFingerprint = desiredIntent?.comparisonFingerprint;
  const initialAction = planGatewayConvergence({
    gateway,
    artifact,
    helm: helmObserved,
    desiredChartFingerprint,
    desiredDeploymentIntentFingerprint,
    deploymentReady: false,
    retirementPolicy: passDeps.retirementUninstallPolicy,
  });
  const action = await refineGatewayConvergenceAction({
    passDeps,
    gateway,
    artifact,
    pendingArtifact,
    runtime,
    helmObserved,
    desiredChartFingerprint,
    desiredDeploymentIntentFingerprint,
    desiredOpts,
    action: initialAction,
  });
  await applyGatewayConvergenceAction(passDeps, {
    gateway, artifact, runtime, desiredOpts, helmObserved, desiredDeploymentIntentFingerprint, liveAdmission, action,
  });
}

async function applyGatewayConvergenceAction(
  passDeps: GatewayConvergencePassDeps,
  input: {
    gateway: DurableGateway;
    artifact: ReleasePayload | null;
    runtime: ConvergingGatewayRuntime | undefined;
    desiredOpts: GatewayUpsertOpts | null;
    helmObserved: ObservedHelmInstance | null;
    desiredDeploymentIntentFingerprint: string | undefined;
    liveAdmission: Awaited<ReturnType<typeof beginLiveStandbyAdmission>>;
    action: GatewayConvergenceAction;
  },
): Promise<void> {
  const { gateway, artifact, runtime, desiredOpts, liveAdmission, action } = input;
  switch (action.kind) {
    case "steady":
      return;
    case "hold-unreleased-chart":
      if (await handleUnreleasedChartVmLifecycle(passDeps, input)) return;
      throw new Error(action.error);
    case "hold-missing-release":
      throw new Error(action.error);
    case "uninstall":
      await uninstallGateway(passDeps, gateway);
      return;
    case "upsert":
      if (liveAdmission === "admitted") return;
      await upsertGateway(passDeps, {
        gateway,
        artifact,
        runtime,
        desiredOpts,
        replicas: action.replicas,
      });
      return;
    case "mark-rebuild-installed":
      if (!artifact) throw new Error(`gateway ${gateway.gatewayId} cannot install a missing rebuild release`);
      await markHeldRebuildInstalled(passDeps, gateway, artifact);
      return;
    case "mark-live":
      if (!artifact) throw new Error(`gateway ${gateway.gatewayId} cannot mark a missing release live`);
      await markGatewayLive(passDeps, gateway, artifact, action.prelaunchRefresh, action.vmReady);
      return;
  }
}

async function handleUnreleasedChartVmLifecycle(
  passDeps: GatewayConvergencePassDeps,
  input: {
    gateway: DurableGateway;
    artifact: ReleasePayload | null;
    runtime: ConvergingGatewayRuntime | undefined;
    desiredOpts: GatewayUpsertOpts | null;
    helmObserved: ObservedHelmInstance | null;
    desiredDeploymentIntentFingerprint: string | undefined;
  },
): Promise<boolean> {
  if (passDeps.pauseVm && observedVmNeedsPause(input)) {
    if (await gatewayRuntimeMutationAllowed(passDeps.store, input.gateway.gatewayId)) {
      await passDeps.pauseVm(input.gateway.gatewayId, input.gateway.ownerUid ?? undefined);
    }
    return true;
  }
  if (observedVmAlreadyPaused(input)) return true;
  if (passDeps.resumeVm && observedVmNeedsResume(input)) {
    await resumeGatewayVm(passDeps, {
      gateway: input.gateway,
      artifact: input.artifact,
      desiredOpts: input.desiredOpts,
      deploymentIntentFingerprint: input.desiredDeploymentIntentFingerprint,
    });
    return true;
  }
  return false;
}

function observedVmNeedsPause(input: {
  gateway: DurableGateway;
  runtime: ConvergingGatewayRuntime | undefined;
  helmObserved: ObservedHelmInstance | null;
}): boolean {
  return input.gateway.desiredStatus === "paused" &&
    input.runtime?.runtime === "gce-vm" && input.helmObserved?.replicas === 1;
}

function observedVmMatchesPinnedIntent(input: {
  gateway: DurableGateway;
  artifact: ReleasePayload | null;
  desiredOpts: GatewayUpsertOpts | null;
  helmObserved: ObservedHelmInstance | null;
}, allowedReplicas: readonly number[]): boolean {
  const { gateway, artifact, desiredOpts, helmObserved } = input;
  if (!artifact || !desiredOpts || !helmObserved) return false;
  const image = gatewayImageFor(gateway, artifact);
  if (helmObserved.imageRepository !== image.imageRepository || helmObserved.imageTag !== image.imageTag) {
    return false;
  }
  return allowedReplicas.some((replicas) => deploymentIntentMatchesWithReplicas({
    desired: desiredOpts,
    observedChartFingerprint: helmObserved.chartFingerprint,
    observedDeploymentIntentFingerprint: helmObserved.deploymentIntentFingerprint ?? undefined,
    replicas,
  }));
}

function observedVmAlreadyPaused(input: {
  gateway: DurableGateway;
  artifact: ReleasePayload | null;
  runtime: ConvergingGatewayRuntime | undefined;
  desiredOpts: GatewayUpsertOpts | null;
  helmObserved: ObservedHelmInstance | null;
}): boolean {
  return input.gateway.desiredStatus === "paused" &&
    input.runtime?.runtime === "gce-vm" &&
    input.helmObserved?.replicas === 0 &&
    observedVmMatchesPinnedIntent(input, [0, 1]);
}

function observedVmNeedsResume(input: {
  gateway: DurableGateway;
  artifact: ReleasePayload | null;
  runtime: ConvergingGatewayRuntime | undefined;
  desiredOpts: GatewayUpsertOpts | null;
  helmObserved: ObservedHelmInstance | null;
}): boolean {
  return input.gateway.desiredStatus === "running" &&
    input.runtime?.runtime === "gce-vm" &&
    input.helmObserved?.replicas === 0 &&
    observedVmMatchesPinnedIntent(input, [0, 1]);
}

async function resumeGatewayVm(
  passDeps: GatewayConvergencePassDeps,
  input: {
    gateway: DurableGateway;
    artifact: ReleasePayload | null;
    desiredOpts: GatewayUpsertOpts | null;
    deploymentIntentFingerprint: string | undefined;
  },
): Promise<void> {
  const { store, log, resumeVm } = passDeps;
  const { gateway, artifact, desiredOpts, deploymentIntentFingerprint } = input;
  if (!resumeVm || !artifact || !desiredOpts) return;
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  if (gateway.gatewayClass === "isolated") {
    await assertIsolatedRuntimeStorage({ store, runtime: "gce-vm", ownerUid: gateway.ownerUid });
  }
  log(
    `[converge-gateway] ${gateway.gatewayId} resuming parked VM on release ${gateway.desiredRelease} ` +
      `(${desiredOpts.imageTag}) without applying unreleased chart drift`,
  );
  await store.transaction({ label: "converge-gateway.resume-vm-runtime" }, async (transaction) => {
    const current = await transaction.fleetRegistry.get(gateway.gatewayId);
    if (!current) throw new MissingRecordError({ aggregate: "fleet-registry", key: gateway.gatewayId });
    const { docKind: _docKind, gatewayId: _gatewayId, createdAt: _createdAt, ...runtimePatch } = provisioningRuntimeDoc({
      gateway,
      artifact,
      existing: current,
      now: Date.now(),
    });
    await transaction.fleetRegistry.patch(gateway.gatewayId, runtimePatch, { revision: current.revision });
  });
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  await resumeVm({
    gatewayId: gateway.gatewayId,
    imageRepository: desiredOpts.imageRepository,
    imageTag: desiredOpts.imageTag,
    ownerUid: gateway.ownerUid ?? undefined,
    deploymentIntentFingerprint,
  });
}

function readPendingGatewayArtifact(store: PlatformStateStore, gateway: DurableGateway, artifact: ReleasePayload | null) {
  return artifact && gateway.latestRelease > gateway.desiredRelease
    ? readGatewayArtifactInStore(store, gateway.gatewayId, gateway.latestRelease)
    : null;
}

async function beginLiveStandbyAdmission(
  passDeps: GatewayConvergencePassDeps,
  input: { gateway: DurableGateway; artifact: ReleasePayload | null; runtime: ConvergingGatewayRuntime | undefined; desiredOpts: GatewayUpsertOpts | null },
): Promise<"ordinary" | "deferred" | "admitted"> {
  const { desiredOpts, gateway, artifact, runtime } = input;
  if (desiredOpts?.hobbyCheckpoint?.mode !== "live") return "ordinary";
  const retained = desiredOpts.hobbyCheckpoint.livePod;
  if (artifact && retained?.retainedImageRecovery) {
    if (!(await gatewayRuntimeMutationAllowed(passDeps.store, gateway.gatewayId))) return "deferred";
    await passDeps.helm.upsertInstance({ ...desiredOpts, ...runtimeUserIdentity(gateway) });
    if (gateway.liveRelease !== gateway.desiredRelease || runtime?.lifecycle !== "serving") {
      await markGatewayLive(passDeps, gateway, artifact, false, { retainedPodUid: retained.podUid });
    }
    return "deferred";
  }
  if (gateway.liveRelease !== null) return "ordinary";
  await upsertGateway(passDeps, { ...input, replicas: 1 });
  return runtime ? "admitted" : "deferred";
}

async function uninstallGateway(
  passDeps: GatewayConvergencePassDeps,
  gateway: DurableGateway,
): Promise<void> {
  const { store, helm, log } = passDeps;
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  log(`[converge-gateway] ${gateway.gatewayId} retired — uninstalling stable release`);
  await helm.removeInstance({ namespace: NAMESPACE, gatewayId: gateway.gatewayId });
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  await store.fleetRegistry.delete(gateway.gatewayId);
}

async function ensureGatewayPodHome(
  deps: Pick<GatewayConvergencePassDeps, "ensureIsolatedPodHome" | "store">,
  input: { gateway: DurableGateway; isolatedPod: boolean; desiredOpts: GatewayUpsertOpts; replicas: number },
): Promise<void> {
  const { gateway, isolatedPod, desiredOpts, replicas } = input;
  if (desiredOpts.ephemeralHomeGiB !== undefined) {
    if (!isolatedPod || desiredOpts.hobbyCheckpoint) throw new Error(`gateway ${gateway.gatewayId}: ephemeral home requires an ordinary isolated Pod`);
    return;
  }
  if (desiredOpts.hobbyCheckpoint && !isolatedPod) {
    throw new Error(`Hobby checkpoint ${gateway.gatewayId} requires an isolated cluster runtime`);
  }
  if (!isolatedPod || replicas === 0 || desiredOpts.hobbyCheckpoint) return;
  await deps.ensureIsolatedPodHome({
    gatewayId: gateway.gatewayId,
    homeSizeGiB: await isolatedPodHomeSizeGiB(deps.store, gateway),
    served: gateway.liveRelease !== null,
  });
}

async function upsertGateway(
  passDeps: GatewayConvergencePassDeps,
  input: {
    gateway: DurableGateway;
    artifact: ReleasePayload | null;
    runtime: ConvergingGatewayRuntime | undefined;
    desiredOpts: GatewayUpsertOpts | null;
    replicas: number;
  },
): Promise<void> {
  const { store, helm, log } = passDeps;
  const { gateway, artifact, runtime, desiredOpts, replicas } = input;
  if (!desiredOpts) throw new Error(`gateway ${gateway.gatewayId} has no deployable intent`);
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  log(
    `[converge-gateway] ${gateway.gatewayId} → release ${gateway.desiredRelease} ` +
      `(${desiredOpts.imageTag}, replicas=${replicas})`,
  );
  const { docKind: _docKind, ...initialRuntime } = provisioningRuntimeDoc({
    gateway,
    artifact: artifact as ReleasePayload,
    existing: runtime ?? null,
    now: Date.now(),
  });
  const runtimeKind = await stampGatewayRuntime({
    store,
    gatewayId: gateway.gatewayId,
    initial: initialRuntime,
    gatewayClass: gateway.gatewayClass,
    sizingTier: gateway.sizingTier,
    sizingProfile: gateway.sizingProfile,
    ephemeralHomeGiB: gateway.allocation?.ephemeralHomeGiB,
    vmSpec: GATEWAY_VM_SPEC,
    assertStorage: gateway.gatewayClass === "isolated" && replicas > 0
      ? (runtime) => assertIsolatedRuntimeStorage({ store, runtime, ownerUid: gateway.ownerUid })
      : undefined,
    log,
  });
  await store.transaction({ label: "converge-gateway.upsert-runtime" }, async (transaction) => {
    const current = await transaction.fleetRegistry.get(gateway.gatewayId);
    if (!current) throw new MissingRecordError({ aggregate: "fleet-registry", key: gateway.gatewayId });
    const { docKind: _docKind, gatewayId: _gatewayId, createdAt: _createdAt, ...runtimePatch } = provisioningRuntimeDoc({
      gateway,
      artifact: artifact as ReleasePayload,
      existing: current,
      now: Date.now(),
    });
    await transaction.fleetRegistry.patch(gateway.gatewayId, runtimePatch, { revision: current.revision });
  });
  if (!(await gatewayRuntimeMutationAllowed(store, gateway.gatewayId))) return;
  const isolatedPod = runtimeKind === "cluster" && gateway.gatewayClass === "isolated";
  await ensureGatewayPodHome(passDeps, { gateway, isolatedPod, desiredOpts, replicas });
  await helm.upsertInstance({
    ...desiredOpts,
    ...(isolatedPod && !desiredOpts.hobbyCheckpoint ? { rollStrategy: "recreate" as const } : {}),
    ...(runtimeKind === "gce-vm" && replicas === 0 ? { deferVmPause: true } : {}),
    ...runtimeUserIdentity(gateway),
  });
  if (isolatedPod) recheckAfterScaleUp(gateway, runtime, replicas);
}

function recheckAfterScaleUp(gateway: DurableGateway, runtime: ConvergingGatewayRuntime | undefined, replicas: number): void {
  if (isIsolatedGateway(gateway) && replicas === 1 && runtime?.helm.replicas === 0) {
    requestGatewayRecheck(gateway.gatewayId);
  }
}

function runtimeUserIdentity(gateway: DurableGateway): { builderIdentity?: RuntimeUserIdentity } {
  return gateway.ownerUid && gateway.builderSlug
    ? { builderIdentity: { ownerUid: gateway.ownerUid, builderSlug: gateway.builderSlug } }
    : {};
}

function currentReadyVm(
  gateway: DurableGateway,
  root: GatewayRoot,
  runtime: FleetRegistryRecord | null,
  vmReady: ReadyVmObservation,
  imageTag: string | null,
): boolean {
  return imageTag !== null && root.updatedAt === gateway.updatedAt && runtime?.vm?.startedAt === vmReady.vmStartedAt &&
    matchesReadyVm(gateway.gatewayId, runtime, vmReady, imageTag);
}

async function readReadyVmHeartbeat(
  transaction: PlatformStateTransaction,
  gatewayId: string,
  vmReady: ReadyVmObservation | undefined,
): Promise<FleetHeartbeatReport | undefined> {
  if (!vmReady) return undefined;
  const assigned = assignedSlugsFromUserMirror(await transaction.users.records.listByGateway(gatewayId), gatewayId);
  return pollerHeartbeatReport(heartbeatRecordFrom(vmReady.state, assigned), gatewayServiceInternalUrl(gatewayId));
}

async function publishLiveRuntime(input: {
  transaction: PlatformStateTransaction;
  gateway: DurableGateway;
  runtime: FleetRegistryRecord;
  patch: NonNullable<ReturnType<typeof markLiveRuntimePatch>>;
  imageTag: string;
  now: number;
  heartbeat?: FleetHeartbeatReport;
}): Promise<void> {
  const { transaction, gateway, runtime, patch, imageTag, now, heartbeat } = input;
  await transaction.fleetRegistry.patch(gateway.gatewayId, {
    ...patch,
    ...(isInitialIsolatedPrelaunch(gateway) && !heartbeat ? { heartbeat: {
      ...runtime.heartbeat,
      status: "booting",
      version: versionFromImageTag(imageTag),
      internalUrl: gatewayServiceInternalUrl(gateway.gatewayId),
      startedAt: now,
      lastHeartbeatAt: now,
      mountedCustomers: [],
    } } : {}),
  });
  if (heartbeat) await transaction.fleetRegistry.recordHeartbeat(gateway.gatewayId, heartbeat);
}

async function wakeIsolatedGatewayMoves(transaction: PlatformStateTransaction, root: GatewayRoot): Promise<void> {
  if (root.gatewayClass !== "isolated" || root.desiredStatus !== "running" || !root.ownerUid) return;
  const moves = await transaction.journal.operations.listForUid(root.ownerUid, { kind: MIGRATE_USER_KIND, statuses: ["pending"] });
  for (const move of moves) {
    if (move.input?.toGatewayId === root.gatewayId && move.waitingOn === WAITING_FOR_ISOLATED_GATEWAY) {
      await transaction.journal.operations.patch(move.id, { waitingOn: { clear: true }, nextAttemptAt: { clear: true } }, { revision: move.revision });
    }
  }
}

function canPublishVmReadiness(input: {
  gateway: DurableGateway;
  root: GatewayRoot;
  runtime: FleetRegistryRecord | null;
  artifact: ReleasePayload;
  readyImageTag: string;
  prelaunchRefresh: boolean;
  vmReady?: ReadyVmObservation;
}): boolean {
  const { gateway, root, runtime, artifact, readyImageTag, prelaunchRefresh, vmReady } = input;
  if (readDurableRebuildCandidateHome(runtime)?.phase === "preparing") return false;
  if (vmReady) return currentReadyVm(gateway, root, runtime, vmReady, readyImageTag);
  return prelaunchRefresh || !requiresSignedVmReadiness(root, runtime, artifact);
}

function retainedLivePodReady(
  root: GatewayRoot, runtime: FleetRegistryRecord | null, podUid: string, imageTag: string, now: number,
): boolean {
  const observation = runtime?.kubernetes;
  if (runtime?.runtime !== "cluster" || !observation || !root.builderSlug) return false;
  if (![hasFreshReadyKubernetesObservation(runtime, now, GATEWAY_UNREACHABLE_AFTER_MS),
    observation.totalPods === 1, observation.readyPods === 1, observation.pods?.length === 1,
    observation.pods?.[0]?.uid === podUid].every(Boolean)) return false;
  const heartbeat = runtime.heartbeat;
  const heartbeatAt = heartbeat.lastHeartbeatAt;
  if (heartbeatAt === null) return false;
  return [heartbeat.status === "ready", heartbeatAt <= now, now - heartbeatAt <= GATEWAY_UNREACHABLE_AFTER_MS,
    gatewayHeartbeatMatchesImageTag(heartbeat.version, imageTag), heartbeat.configuredBuilder?.state === "claimed",
    heartbeat.mountedCustomers.length === 1, heartbeat.mountedCustomers[0] === root.builderSlug].every(Boolean);
}

export async function markHeldRebuildInstalled(
  { store, log }: Pick<GatewayConvergencePassDeps, "store" | "log">,
  gateway: DurableGateway,
  artifact: ReleasePayload,
): Promise<void> {
  const installed = await store.transaction({ label: "converge-gateway.rebuild-installed" }, async tx => {
    const [root, runtime, targetEmpty] = await Promise.all([
      tx.gateways.roots.get(gateway.gatewayId), tx.fleetRegistry.get(gateway.gatewayId),
      tx.gateways.assignments.isEmpty(gateway.gatewayId),
    ]);
    if (!root || !runtime || !targetEmpty || root.liveRelease !== null ||
        root.desiredRelease !== gateway.desiredRelease || runtime.lifecycle !== "provisioning") return false;
    const candidate = readDurableRebuildCandidateHome(runtime);
    if (!candidate || !observedRebuildCandidateBuild(root, runtime, artifact, Date.now(), { phase: "held" })) return false;
    const source = await tx.gateways.assignments.get(candidate.sourceGatewayId, candidate.uid);
    if (!source || source.state !== "serving" || source.slug !== root.builderSlug || source.epoch !== candidate.sourceAssignmentEpoch) return false;

    await tx.gateways.roots.patch(gateway.gatewayId, {
      liveRelease: root.desiredRelease,
      updatedAt: Date.now(),
      updatedBy: "converge-gateway-rebuild",
    }, { updatedAt: root.updatedAt });
    return true;
  });
  if (installed) log(`[converge-gateway] ${gateway.gatewayId} installed held rebuild release ${gateway.desiredRelease}`);
}

async function promotedRegistryPublicationAllowed(
  tx: PlatformStateTransaction, root: GatewayRoot, runtime: FleetRegistryRecord | null, vmReady?: ReadyVmObservation,
): Promise<boolean> {
  if (runtime?.lifecycle !== "provisioning") return true;
  const candidate = readDurableRebuildCandidateHome(runtime);
  if (candidate?.phase !== "promoted") return true;
  if (!vmReady || candidate.instanceId !== runtime.vm?.instanceId) return false;
  const assignment = await tx.gateways.assignments.get(root.gatewayId, candidate.uid);
  return [
    assignment?.state === "serving", assignment?.slug === root.builderSlug,
    assignment?.epoch === candidate.sourceAssignmentEpoch + 1,
    vmReady.state.users.length === 1, vmReady.state.users[0] === root.builderSlug,
  ].every(Boolean);
}

export async function markGatewayLive(
  passDeps: Pick<GatewayConvergencePassDeps, "store" | "log">,
  gateway: DurableGateway,
  artifact: ReleasePayload,
  prelaunchRefresh = false,
  readiness?: ReadyVmObservation | { retainedPodUid: string },
): Promise<void> {
  const retained = readiness && "retainedPodUid" in readiness ? readiness : undefined;
  const vmReady = readiness && "endpoint" in readiness ? readiness : undefined;
  const { store, log } = passDeps;
  const imageTag = gatewayImageFor(gateway, artifact).imageTag;
  const now = Date.now();
  const markedLive = await store.transaction({ label: "converge-gateway.mark-live" }, async (transaction) => {
    const root = await transaction.gateways.roots.get(gateway.gatewayId);
    if (!root || ![fleetControllerMayMarkGatewayLive(root, gateway.desiredRelease), root.desiredStatus === gateway.desiredStatus,
      root.runtimeRestartFence === undefined, root.retirementClaim == null].every(Boolean)) return false;
    const runtimePatch = markLiveRuntimePatch(gateway);
    const runtime = prelaunchRefresh || runtimePatch ? await transaction.fleetRegistry.get(gateway.gatewayId) : null;
    if (retained && !retainedLivePodReady(root, runtime, retained.retainedPodUid, imageTag, now)) return false;
    const readyImageTag = expectedReadyImageTag(root, runtime, artifact);
    if (!readyImageTag || !canPublishVmReadiness({ gateway, root, runtime, artifact, readyImageTag, prelaunchRefresh, vmReady })) {
      log(`[converge-gateway] ${gateway.gatewayId} VM readiness identity changed; deferring release`);
      return false;
    }
    if (prelaunchRefresh && (!runtimeMatchesPrelaunchRelease(root, runtime, gatewayImageFor(root, artifact)) ||
      !(await isolatedPrelaunchReserved({ reader: transaction, gateway: root, expectedGateway: gateway })))) {
      log(`[converge-gateway] ${gateway.gatewayId} prelaunch reservation changed; deferring release`);
      return false;
    }
    if (!(await promotedRegistryPublicationAllowed(transaction, root, runtime, vmReady))) return false;
    const heartbeat = await readReadyVmHeartbeat(transaction, gateway.gatewayId, vmReady);
    await wakeIsolatedGatewayMoves(transaction, root);
    await transaction.gateways.roots.patch(
      gateway.gatewayId,
      { liveRelease: gateway.desiredRelease, updatedAt: now, updatedBy: "converge-gateway" },
      { updatedAt: root.updatedAt },
    );
    if (runtimePatch) {
      if (!runtime) throw new MissingRecordError({ aggregate: "fleet-registry", key: gateway.gatewayId });
      await publishLiveRuntime({ transaction, gateway, runtime, patch: runtimePatch, imageTag, now, heartbeat });
    }
    return true;
  });
  if (markedLive) log(`[converge-gateway] ${gateway.gatewayId} release ${gateway.desiredRelease} is live`);
}

function observedHelmInstance(
  instance: HelmInstancesMap[string] | undefined,
): ObservedHelmInstance | null {
  if (!instance) return null;
  return {
    imageRepository: instance.image.repository ?? null,
    imageTag: instance.image.tag ?? null,
    replicas: typeof instance.replicas === "number" ? instance.replicas : 1,
    chartFingerprint: instance.chartFingerprint,
    deploymentIntentFingerprint: instance.deploymentIntentFingerprint ?? null,
  };
}

function assertProvenCheckpointContinuation(gateway: DurableGateway, hobbyCheckpoint: HobbyCheckpointPod | undefined): void {
  if (hobbyCheckpoint?.mode === "cold" && gateway.liveRelease === null) {
    throw new Error(`Cannot continue checkpoint ${gateway.gatewayId} before its first live release`);
  }
  if (hobbyCheckpoint?.mode === "live" && gateway.desiredStatus !== "running") {
    throw new Error(`Cannot reuse paused or draining live standby ${gateway.gatewayId}`);
  }
}

function currentGatewaySettings(chartFingerprint: string) {
  return gatewayDeploymentSettings({
    namespace: NAMESPACE, environment: ENVIRONMENT_SETTINGS,
    chartPath: GATEWAY_CHART, valuesFile: GATEWAY_VALUES_FILE, chartFingerprint,
  });
}

async function prepareDesiredGatewayIntent(input: {
  passDeps: Pick<GatewayConvergencePassDeps, "prepareGatewayConfig" | "chartFingerprint" | "store" | "resolveHobbyCheckpointPod">;
  gateway: DurableGateway;
  artifact: ReleasePayload | null;
  instance: HelmInstancesMap[string] | undefined;
}): Promise<{ opts: GatewayUpsertOpts; comparisonFingerprint?: string } | null> {
  const { passDeps, gateway, artifact, instance } = input;
  if (!artifact || gateway.desiredStatus === "retired") return null;
  const prepared = await passDeps.prepareGatewayConfig(gateway);
  const hobbyCheckpoint = await passDeps.resolveHobbyCheckpointPod?.({ store: passDeps.store, gateway, artifact });
  assertProvenCheckpointContinuation(gateway, hobbyCheckpoint);
  const opts = gatewayUpsertOptsFromRelease({
    ...currentGatewaySettings(passDeps.chartFingerprint),
    gateway: prepared,
    artifact,
    hobbyCheckpoint,
    replicas: gateway.desiredStatus === "paused" ? 0 : 1,
  });
  return {
    opts,
    comparisonFingerprint: hobbyCheckpoint?.mode === "live" ? undefined : deploymentIntentFingerprintForComparison({
      desired: opts,
      observedChartFingerprint: instance?.chartFingerprint,
      observedDeploymentIntentFingerprint: instance?.deploymentIntentFingerprint,
      applyChartDrift: gatewayReleaseAuthorizesChartDrift(gateway),
    }),
  };
}

async function convergeGatewaysIfConfigured(
  deps: ControllerDeps,
  gatewayIds?: readonly string[],
  signal?: AbortSignal,
): Promise<void> {
  if (!deps.convergeGateways || signal?.aborted) return;
  try {
    await (signal ? deps.convergeGateways(gatewayIds, signal) : deps.convergeGateways(gatewayIds));
  } catch (err) {
    if (signal?.aborted) return;
    deps.log(`[converge-gateway] ⚠ pass failed: ${err instanceof Error ? err.message : String(err)}`);
  }
}

function convergeAfterVmRuntimeChange(
  convergeGateways: (gatewayIds: readonly string[]) => Promise<void>,
  log: (msg: string) => void,
): (gatewayId: string) => void {
  return (gatewayId) => {
    void convergeGateways([gatewayId]).catch((err: unknown) => {
      log(`[converge-gateway] ⚠ ${gatewayId}: converge after its VM runtime change settled failed: ${err instanceof Error ? err.message : String(err)}; requeued`);
      requestReconcileTickRef.fire?.(gatewayId);
    });
  };
}

export function serializeGatewayConvergence(
  convergeGateways: (gatewayIds?: readonly string[]) => Promise<void>,
): ((gatewayIds?: readonly string[]) => Promise<void>) & { runExclusive: typeof runGatewayRuntimeExclusive } {
  return Object.assign((gatewayIds?: readonly string[]) => runGatewayRuntimeExclusive(() => convergeGateways(gatewayIds)), {
    runExclusive: runGatewayRuntimeExclusive,
  });
}

async function runReconcilePhase<T>(
  deps: ControllerDeps,
  phase: string,
  work: () => Promise<T>,
  scope?: string,
): Promise<T> {
  const label = scope ? `phase=${phase} ${scope}` : `phase=${phase}`;
  const startedAt = Date.now();
  deps.log(`[glm-controller] reconcile ${label} started`);
  try {
    return await work();
  } finally {
    deps.log(
      `[glm-controller] reconcile ${label} completed durationMs=${Math.max(0, Date.now() - startedAt)}`,
    );
  }
}

async function reconcileOnce(
  deps: ControllerDeps,
  dependenciesSyncedGatewayIds: ReadonlySet<string>,
  signal?: AbortSignal,
): Promise<void> {
  if (signal?.aborted) return;
  const runtime = await runReconcilePhase(deps, "durable-state", async () => {
    const state = await readDurableRuntimeGateways(deps.store);
    assertDurableRuntimeState(state);
    return state;
  });
  if (signal?.aborted) return;
  await runReconcilePhase(deps, "runtime-dependencies", () =>
    syncDurableRuntimeDependencies(
      deps,
      runtime.gateways.filter((gateway) => !dependenciesSyncedGatewayIds.has(gateway.gatewayId)),
      signal,
    )
  );
  if (signal?.aborted) return;
  await runReconcilePhase(deps, "convergence", () => convergeGatewaysIfConfigured(deps, undefined, signal));
  if (signal?.aborted) return;
  await runReconcilePhase(deps, "fleet-ingress", () => syncFleetIngressIfConfigured(deps, signal));
}

async function reconcileGatewayChanges(
  deps: ControllerDeps,
  gatewayIds: readonly string[],
  signal?: AbortSignal,
): Promise<void> {
  if (signal?.aborted) return;
  const scope = `gateways=${gatewayIds.length}`;
  const runtime = await runReconcilePhase(deps, "durable-state", async () => {
    const state = await readTargetedDurableRuntimeGateways(deps.store, gatewayIds);
    assertDurableRuntimeState(state);
    return state;
  }, scope);
  if (signal?.aborted) return;
  await runReconcilePhase(deps, "runtime-dependencies", () =>
    syncDurableRuntimeDependencies(deps, runtime.gateways, signal), scope);
  if (signal?.aborted) return;
  await runReconcilePhase(deps, "convergence", () =>
    convergeGatewaysIfConfigured(deps, gatewayIds, signal), scope);
}

export function startReconciler(
  deps: ControllerDeps & { informer: FleetInformer; signal?: AbortSignal },
): () => void {
  return startReconcileLoop({
    informer: deps.informer,
    log: deps.log,
    retryMs: deps.reconcileRetryMs ?? RECONCILE_RETRY_MS_DEFAULT,
    safetyRefreshMs: deps.reconcileSafetyRefreshMs,
    signal: deps.signal,
    tickRequests: requestReconcileTickRef,
    reconcileGateways: (gatewayIds, signal) => reconcileGatewayChanges(deps, gatewayIds, signal),
    reconcileAll: (dependenciesSyncedGatewayIds, signal) => reconcileOnce(deps, dependenciesSyncedGatewayIds, signal),
  });
}

export function startOperationWorker(
  deps: ControllerDeps,
  informer?: FleetInformer,
  signal?: AbortSignal,
): () => void {
  return startOperationWorkerLoop({
    store: deps.store,
    informer,
    signal,
    log: deps.log,
    claim: (operation) => claimOperation(operation, deps),
    run: (operation) => runClaimedOperation(operation, deps),
  });
}

// Restart re-drive candidates. The predicate below admits only migrations with
// durable migration or recovery state; legacy rollout sub-operations remain rollout-owned.
const RESUMABLE_OP_KINDS: ReadonlySet<string> = new Set([
  "gateway-vm",
  "prewarm-gateway",
  "rollout",
  "restart-gateway",
  MIGRATE_USER_KIND,
  "suspend-user",
  "erase-user",
]);

function operationIsRestartResumable(op: Operation): boolean {
  if (op.kind === "rollout") return true;
  return operationNeedsDurableRestartResume(op);
}

async function allowOfflineMigrationWorkerClaim(tx: PlatformStateTransaction, operation: Stored<OperationRecord>, deps: ControllerDeps): Promise<boolean> {
  const recovery = operation.schedulerHandoff?.forwardRecovery?.offlineSourceRecovery;
  if (recovery?.phase !== "stopped-original" || !deps.observeHeldNativeStoppedOriginal) return false;
  await assertHeldNativeOfflineSourceClaimable(tx, operation);
  return true;
}

async function allowMigrationWorkerClaim(tx: PlatformStateTransaction, operation: Stored<OperationRecord>, deps: ControllerDeps): Promise<boolean> {
  if (hasDurableRebuildRollback(operation)) {
    if (!GATEWAY_VM_SPEC) return false;
    await assertDurableRebuildRollbackClaimable(tx, operation);
    return true;
  }
  if (operation.input.compensatingNativeReturn !== undefined) {
    if (!deps.assertCompensatingNativeReturnClaimable) return false;
    await deps.assertCompensatingNativeReturnClaimable(tx, operation);
    return true;
  }
  if (operation.schedulerHandoff?.forwardRecovery && await readNativeReturnTargetDrain(tx, operation)) return false;
  if (operation.schedulerHandoff?.forwardRecovery?.offlineSourceRecovery) return allowOfflineMigrationWorkerClaim(tx, operation, deps);
  const restoreReclaim = operation.input.durableRebuild === true && operation.input.source === "operator-durable-rebuild"
    ? () => assertPlannedRebuildReclaim(tx, operation)
    : undefined;
  await assertMigrationRestartUnfenced(tx, operation.input, restoreReclaim);
  return true;
}

async function queueOperationBehindHomeArchive(tx: PlatformStateTransaction, operation: Stored<OperationRecord>, archive: string) {
  const waitingOn = `home archive ${archive}`;
  if (operation.waitingOn !== waitingOn) await tx.journal.operations.patch(operation.id, { waitingOn });
  return { outcome: "queued" as const };
}

async function assertDirectGatewayVmClaimUnfenced(tx: PlatformStateTransaction, operation: Operation) {
  const { action, gatewayId } = operation.input;
  if (operation.kind === "gateway-vm" && typeof gatewayId === "string" &&
      GATEWAY_VM_ACTIONS.some(vmAction => vmAction === action)) {
    await assertGatewayRuntimeMutationUnfencedInStore(tx, gatewayId);
  }
}

async function attemptClaimOrQueueOperation(
  op: Operation,
  deps: ControllerDeps,
): Promise<{ outcome: "claimed" | "queued" | "skipped"; fresh?: Operation }> {
  try {
    return await deps.store.transaction({ label: "operation-worker.claim" }, async (tx) => {
      const stored = await tx.journal.operations.get(op.id);
      if (stored === null) return { outcome: "skipped" as const };
      await assertSharedHeldReturnMaintenanceUnfenced(tx, stored);
      const blockingArchive = GATEWAY_VM_SPEC ? await rearmArchiveBeforeAccountOperation(tx, stored) : null;
      if (blockingArchive) return queueOperationBehindHomeArchive(tx, stored, blockingArchive);
      if (await reconcileSupersededSharedPlacement(tx, stored, Date.now()) !== "unaffected") return { outcome: "skipped" as const };
      const freshOperation = operationFromRecord(stored);
      if (await closeUnstartedCrossBuildEnvironmentRollout(tx, freshOperation, Date.now())) return { outcome: "skipped" as const };
      await assertOwnerOperationUnfenced(tx, op.id, freshOperation.input);
      if (freshOperation.kind === "migrate-user") {
        if (!(await allowMigrationWorkerClaim(tx, stored, deps))) return { outcome: "skipped" as const };
      }
      await assertDirectGatewayVmClaimUnfenced(tx, freshOperation);
      let runningOpsSameKind: OperationRef[] = [];
      let pendingOpsSameKind: PendingOperationRef[] = [];
      if (freshOperation.kind === PARKED_PREWARM_KIND) {
        const running = await tx.journal.operations.listByKind(PARKED_PREWARM_KIND, ["running"]);
        runningOpsSameKind = running.map(({ id, kind, input }) => ({ id, kind, input }));
      } else if (isSeriallyExclusiveKind(op.kind)) {
        const [running, pending] = await Promise.all([
          tx.journal.operations.listByStatus(["running"]),
          tx.journal.operations.listByStatus(["pending"]),
        ]);
        const [heldForDeparture, yieldingToRecoveredRollout] = await Promise.all([
          nativeReturnAllowsSharedDeparture(tx, stored, pending, Date.now()),
          sharedDeparturesYieldingToRecoveredRollout(tx, stored, pending),
        ]);
        runningOpsSameKind = running.flatMap((runningOperation) =>
          isSeriallyExclusiveKind(runningOperation.kind) ? [{
            id: runningOperation.id,
            kind: runningOperation.kind,
            status: runningOperation.status,
            input: runningOperation.input,
            schedulerHandoff: runningOperation.schedulerHandoff,
            userMigrationV2: runningOperation.userMigrationV2,
            cutoverCommittedAt: runningOperation.cutoverCommittedAt,
          }] : []);
        pendingOpsSameKind = await Promise.all(pending.filter(operation => isSeriallyExclusiveKind(operation.kind))
          .map(async (pendingOperation) => ({
            sharedStoreBlocked: isUnstartedSharedPlacementMove(freshOperation) && waitingForSharedStores(pendingOperation, Date.now()),
            heldForSharedDeparture: heldForDeparture.has(pendingOperation.id) || yieldingToRecoveredRollout.has(pendingOperation.id),
            verifiedIncomingActivationYield: await verifiedIncomingSharedMoveCanYield(tx, stored, pendingOperation),
            sharedDestinationReleased: !isOperationStallParked(pendingOperation) &&
              usesOnlySharedDestinationWhileBackingOff(freshOperation, pendingOperation, Date.now()) &&
              await queuedSharedMigrationNeverTouchedDestinationInStore(tx, pendingOperation, pendingOperation.id),
            id: pendingOperation.id,
            kind: pendingOperation.kind,
            status: pendingOperation.status,
            unstartedPlacementMove: isUnstartedSharedPlacementMove(pendingOperation),
            origin: pendingOperation.origin,
            unstartedBuilderReturn: isUnstartedUserReturn(pendingOperation),
            gatewayCompatibilityPending: pendingOperation.output?.gatewayCompatibilityPending === true,
            input: pendingOperation.input,
            output: pendingOperation.output,
            schedulerHandoff: pendingOperation.schedulerHandoff,
            createdAt: pendingOperation.createdAt,
            queuedAt: pendingOperation.queuedAt,
            nextAttemptAt: isOperationStallParked(pendingOperation) ? null : pendingOperation.nextAttemptAt,
            userMigrationV2: pendingOperation.userMigrationV2,
            cutoverCommittedAt: pendingOperation.cutoverCommittedAt,
          })));
      }

      const rolloutLanes = await readOperationRolloutLanes(
        tx,
        [{ id: op.id, kind: freshOperation.kind, input: freshOperation.input }, ...runningOpsSameKind, ...pendingOpsSameKind],
      );
      const decision = decideOperationClaim({
        op: withOperationRolloutLane({
          id: op.id,
          kind: op.kind,
          status: freshOperation.status,
          origin: freshOperation.origin,
          unstartedBuilderReturn: isUnstartedUserReturn(freshOperation),
          gatewayCompatibilityPending: freshOperation.output?.gatewayCompatibilityPending === true,
          createdAt: freshOperation.createdAt,
          queuedAt: freshOperation.queuedAt,
          nextAttemptAt: freshOperation.nextAttemptAt,
          stallPark: freshOperation.stallPark,
          input: freshOperation.input,
          schedulerHandoff: freshOperation.schedulerHandoff,
          userMigrationV2: freshOperation.userMigrationV2,
          cutoverCommittedAt: freshOperation.cutoverCommittedAt,
        }, rolloutLanes),
        now: Date.now(),
        runningOpsSameKind: runningOpsSameKind.map((operation) => withOperationRolloutLane(operation, rolloutLanes)),
        pendingOpsSameKind: pendingOpsSameKind.map((operation) => withOperationRolloutLane(operation, rolloutLanes)),
      });

      if (decision.outcome === "skip") return { outcome: "skipped" as const };
      if (decision.outcome === "queue") {
        if (freshOperation.waitingOn !== decision.waitingOn) {
          await tx.journal.operations.patch(op.id, { waitingOn: decision.waitingOn });
        }
        return { outcome: "queued" as const };
      }
      const now = Date.now();
      const firstStartedAt = operationFirstStartedAt(freshOperation, now);
      await tx.journal.operations.patch(op.id, {
        status: "running",
        startedAt: now,
        firstStartedAt,
        lastProgressAt: now,
        waitingOn: { clear: true },
        nextAttemptAt: { clear: true },
        queuedAt: { clear: true },
      });
      // The completion write derives attempts/attemptHistory from the op the
      // handler ran with — hand back the transaction's fresh read so a stale
      // worker snapshot can't reset the retry cap or drop history.
      return { outcome: "claimed" as const, fresh: { ...freshOperation, status: "running", startedAt: now, firstStartedAt } };
    });
  } catch (err) {
    deps.log(
      `[glm-controller] claim transaction failed op=${op.id}: ${err instanceof Error ? err.message : String(err)}`,
    );
    return { outcome: "skipped" };
  }
}

async function claimOperation(operation: Operation, deps: ControllerDeps): Promise<Operation | undefined> {
  const claim = await attemptClaimOrQueueOperation(operation, deps);
  if (claim.outcome === "queued") {
    deps.log(`[glm-controller] op=${operation.id} kind=${operation.kind} queued — waiting on a conflicting op`);
    return;
  }
  if (claim.outcome !== "claimed" || !claim.fresh) return;
  deps.log(`[glm-controller] claim op=${operation.id} kind=${operation.kind}`);
  return claim.fresh;
}

export async function processOperation(op: Operation | OperationAuditRecord, deps: ControllerDeps): Promise<void> {
  if (isOperationAuditRow(op)) return;
  const claimed = await claimOperation(op as Operation, deps);
  if (claimed) await runClaimedOperation(claimed, deps);
}

export async function drainPendingOperationsOnce(deps: ControllerDeps): Promise<void> {
  // Equality-only query, FIFO sort in memory: status+createdAt has no
  // composite index and must never need one — an orderBy here throws
  // FAILED_PRECONDITION in the real Firestore and silently kills the drain.
  const ops = (await deps.store.journal.operations.listByStatus(["pending"]))
    .map(operationFromRecord)
    .sort(compareOperationQueueOrder);
  for (const op of ops) {
    await processOperation(op, deps);
  }
}

export async function claimOperationsUnblockedByCutover(
  cutOver: Operation,
  deps: ControllerDeps,
): Promise<void> {
  const released = fleetOperationLockResources(cutOver);
  if (released.size === 0) return;
  const unblocked = (await deps.store.journal.operations.listByStatus(["pending"]))
    .map(operationFromRecord)
    .filter((op) => [...fleetOperationLockResources(op)].some((resource) => released.has(resource)))
    .sort(compareOperationQueueOrder);
  for (const op of unblocked) {
    void processOperation(op, deps).catch((err) => {
      deps.log(
        `[glm-controller] ⚠ post-cutover claim failed op=${op.id}: ${err instanceof Error ? err.message : String(err)}`,
      );
    });
  }
}

export function startOperationQueueDrain(
  deps: ControllerDeps,
  intervalMs: number = OPERATION_QUEUE_DRAIN_MS_DEFAULT,
  signal?: AbortSignal,
): () => void {
  return startOperationQueueDrainLoop({
    log: deps.log,
    intervalMs,
    signal,
    drainOnce: () => drainPendingOperationsOnce(deps),
  });
}

// Re-adopt an op the previous controller instance left `running` (orphaned by a
// deploy/restart mid-op) and re-drive it. Bumps the liveness heartbeat so the
// stuck-op reaper gives the resumed run a fresh budget, and records resumeCount.
// The op stays `running` throughout — a resumed rollout still holds the serial
// lock other pending rollout ops queue behind.
export async function reAdoptAndRunOperation(
  op: Operation,
  deps: ControllerDeps,
): Promise<void> {
  let adopted: Operation | null = null;
  try {
    adopted = await deps.store.transaction({ label: "operation-worker.re-adopt" }, async (tx) => {
      const stored = await tx.journal.operations.get(op.id);
      if (stored === null || stored.status !== "running") return null;
      const freshOperation = operationFromRecord(stored);
      const now = Date.now();
      const timing = {
        startedAt: now,
        firstStartedAt: operationFirstStartedAt(freshOperation, now),
        lastResumedAt: now,
        lastProgressAt: now,
        resumeCount: (typeof freshOperation.resumeCount === "number" ? freshOperation.resumeCount : 0) + 1,
      };
      await tx.journal.operations.patch(op.id, timing);
      return { ...freshOperation, ...timing };
    });
  } catch (err) {
    deps.log(
      `[glm-controller] re-adopt transaction failed op=${op.id}: ${err instanceof Error ? err.message : String(err)}`,
    );
    return;
  }
  if (!adopted) {
    deps.log(`[glm-controller] op=${op.id} no longer running — skip resume`);
    return;
  }
  await runClaimedOperation(adopted, deps);
}

// Run an op whose status is already `running` (freshly claimed or re-adopted):
// invoke its handler, persist step progress (with a liveness heartbeat), then
// complete it — or, for a transient failure under the attempt cap, requeue it to
// `pending` with backoff (operation-retry.ts) instead of failing it terminally.
async function runClaimedOperation(
  op: Operation,
  deps: ControllerDeps,
): Promise<void> {
  const operations = deps.store.journal.operations;
  const { ctx, steps } = createOperationContext({
    assertActiveClaim: async (allowCancelled) => {
      assertActiveOperationClaim(op, await operations.get(op.id), allowCancelled);
    },
    userRestore: {
      assertSettled: async () => {
        const fresh = await operations.get(op.id);
        assertActiveOperationClaim(op, fresh);
        assertUserRestoreSettled(op, fresh?.restoreAttempt);
      },
      begin: async (input) => {
        if (typeof op.startedAt !== "number") throw new Error("user restore requires an active claim");
        const { resume, ...scope } = input;
        const restore = {
          ...scope, operationId: op.id, claimStartedAt: op.startedAt, attemptId: randomUUID(),
        };
        const stateDeps: FleetStateDeps = { store: deps.store };
        const owned = await runGatewayRuntimeExclusive(() => beginUserRestore(stateDeps, restore, { resume }));
        return () => acknowledgeUserRestore(stateDeps, owned);
      },
    },
    persist: async (next) => {
      await deps.store.transaction({ label: "operation-worker.persist-steps" }, async (tx) => {
        const data = await tx.journal.operations.get(op.id);
        if (data?.startedAt !== op.startedAt) {
          deps.log(`[glm-controller] op=${op.id} step progress discarded because the operation was re-claimed`);
          return;
        }
        await tx.journal.operations.patch(op.id, { steps: next, lastProgressAt: Date.now() });
      });
    },
    persistSchedulerHandoff: async (state) => {
      await deps.store.transaction({ label: "operation-worker.persist-scheduler-handoff" }, async (tx) => {
        const data = await tx.journal.operations.get(op.id);
        if (data?.status !== "running" || data.startedAt !== op.startedAt) {
          throw new Error("scheduler handoff operation is no longer owned by this attempt");
        }
        await tx.journal.operations.patch(op.id, { schedulerHandoff: state, schedulerHandoffReleased: false, lastProgressAt: Date.now() });
      });
    },
    persistCutoverCommitted: async (at) => {
      await deps.store.transaction({ label: "operation-worker.persist-cutover" }, async (tx) => {
        const data = await tx.journal.operations.get(op.id);
        if (data?.status !== "running" || data.startedAt !== op.startedAt) {
          throw new Error("cutover record operation is no longer owned by this attempt");
        }
        await tx.journal.operations.patch(op.id, { cutoverCommittedAt: at, lastProgressAt: Date.now() });
      });
      void claimOperationsUnblockedByCutover(op, deps).catch((err) => {
        deps.log(
          `[glm-controller] ⚠ post-cutover queue scan failed op=${op.id}: ${err instanceof Error ? err.message : String(err)}`,
        );
      });
    },
    persistUserMigrationV2: async (state) => {
      await deps.store.transaction({ label: "operation-worker.persist-customer-migration" }, async (tx) => {
        const data = await tx.journal.operations.get(op.id);
        assertActiveOperationClaim(op,data,true);
        if (!data) throw new Error("user migration V2 operation unavailable");
        if (sourceTransferBlocksRelease(data.sourceTransferExecution) && state.phase !== "sourceQuiesced") throw new Error("source transfer termination not observed");
        const current = data.userMigrationV2;
        if (current) {
          if (
            current.operationId !== state.operationId ||
            current.migrationId !== state.migrationId ||
            !isUserMigrationV2Transition(current.phase, state.phase)
          ) {
            throw new Error(
              `user migration V2 state conflict: ${current.phase} -> ${state.phase}`,
            );
          }
        } else if (state.phase !== "initialized" || state.operationId !== op.id) {
          throw new Error("user migration V2 must start with its operation-bound initialized state");
        }
        await tx.journal.operations.patch(op.id, {
          userMigrationV2: state,
          lastProgressAt: Date.now(),
        });
      });
    },
    cancellationRequested: async () => (await operations.get(op.id))?.cancellationRequestedAt !== undefined,
    log: deps.log,
    opId: op.id,
  });

  const result = await routeOperation(op, deps.handlers, ctx);
  const completion = await deps.store.transaction({ label: "operation-worker.complete" }, async (tx) => {
    const freshOp = await tx.journal.operations.get(op.id);
    if (freshOp === null) return null;
    if (!shouldPersistClaimedOperationCompletion({ status: freshOp.status, startedAt: freshOp.startedAt, claimedStartedAt: op.startedAt })) return null;
    const now = Date.now();
    const completion = buildOperationCompletionUpdate({
      op: {
        id: op.id,
        kind: freshOp.kind,
        origin: freshOp.origin,
        createdBy: freshOp.createdBy,
        input: freshOp.input,
        attempts: freshOp.attempts,
        attemptHistory: freshOp.attemptHistory,
        startedAt: freshOp.startedAt,
        output: freshOp.output,
        userMigrationV2: freshOp.userMigrationV2,
        schedulerHandoff: freshOp.schedulerHandoff,
        schedulerHandoffReleased: freshOp.schedulerHandoffReleased,
        cutoverCommittedAt: freshOp.cutoverCommittedAt,
        sourceTransferExecution: freshOp.sourceTransferExecution,
      },
      result,
      steps,
      now,
    });
    const verifiedDeletion = verifiedDeletionCompletion(result);
    if (verifiedDeletion) {
      const job = await tx.jobs.deletions.get(verifiedDeletion.deletionId);
      if (!job) throw new MissingRecordError({ aggregate: "customer-deletion-job", key: verifiedDeletion.deletionId });
      if (!job.uid || job.erasureOperationId !== freshOp.id ||
          job.archiveId !== verifiedDeletion.archiveId || job.verifiedAt === undefined) {
        throw new Error(`verified deletion has no matching erasure proof: ${verifiedDeletion.deletionId}`);
      }
      await tx.jobs.deletions.patch(verifiedDeletion.deletionId, {
        ...verifiedDeletionJobPatch(verifiedDeletion.archiveId, Date.now()),
        verificationOwnerDigest: deletionVerificationOwnerDigest(verifiedDeletion.deletionId, job.uid),
      }, { status: ["verified_pending_completion"] });
    }
    return persistOperationCompletion(tx, freshOp, completion, now);
  });
  if (!completion) {
    deps.log(`[glm-controller] op=${op.id} completion discarded because the operation was cancelled or re-claimed`);
    return;
  }

  if (result.success) {
    deps.log(`[glm-controller] op=${op.id} kind=${op.kind} → succeeded${operationElapsed(op, Date.now())}`);
    return;
  }

  if (completion.status === "pending") {
    if (result.waitingForHomeArchiveProvider === true) {
      deps.log(`[glm-controller] op=${op.id} waiting for home archive provider: ${result.error ?? "pending"}`);
      return;
    }
    deps.log(
      `[glm-controller] op=${op.id} attempt ${String(completion.attempts)} failed transiently — ${result.error ?? "unknown error"} — retrying`,
    );
    return;
  }

  deps.log(`[glm-controller] op=${op.id} kind=${op.kind} → failed${operationElapsed(op, Date.now())} (${result.error})`);
}

function buildHeartbeatPollerCoreDeps(
  { store, informer }: { store: PlatformStateStore; informer: FleetInformer },
  log: (msg: string) => void,
  privateKey: string,
): Omit<GatewayHeartbeatPollerDeps, "evictSlug" | "listActiveMigrations"> {
  const polledHeartbeats = new Map<string, unknown>();
  const polledRuntimes = new Map<string, unknown>();
  const fetchFleetState = createFleetStateFetcher({
    privateKey,
    resolveBaseUrl: (gatewayId) => gatewayFleetBaseUrl({
      runtimeDoc: polledRuntimes.get(gatewayId),
      gatewayId,
      namespace: NAMESPACE,
      port: FLEET_CONTROLLER_PORT,
    }),
    timeoutMs: GATEWAY_HEALTH_TIMEOUT_MS,
    log,
  });
  return {
    listGatewayIds: async () => {
      const mirrored = informer.fleetRegistryWithoutMalformed();
      if (mirrored !== null && mirrored.malformedKeys.length > 0) {
        log(`[glm-controller] ⚠ heartbeat poll skips malformed runtime record(s): ${mirrored.malformedKeys.join(", ")}`);
      }
      const records = mirrored?.records ?? await store.fleetRegistry.list();
      polledHeartbeats.clear();
      polledRuntimes.clear();
      for (const record of records) {
        polledHeartbeats.set(record.gatewayId, record.heartbeat);
        polledRuntimes.set(record.gatewayId, record);
      }
      const paused = new Set((informer.gateways() ?? [])
        .filter(gateway => gateway.desiredStatus === "paused")
        .map(gateway => gateway.gatewayId));
      return heartbeatPollInstanceIds(records, paused);
    },
    fetchFleetState,
    readAssignedSlugs: async (instanceId) => {
      const runtime = informer.fleetRegistryWithoutMalformed()?.records.find((record) => record.gatewayId === instanceId) ??
        await store.fleetRegistry.get(instanceId);
      if (runtime === null) return [];
      const mirroredUsers = informer.usersWithoutMalformed()?.records;
      return assignedSlugsFromUserMirror(
        mirroredUsers ?? await store.users.records.listByGateway(runtime.gatewayId),
        runtime.gatewayId,
      );
    },
    writeHeartbeat: async (gatewayId, record) => {
      const heartbeat = pollerHeartbeatReport(record, gatewayServiceInternalUrl(gatewayId));
      if (heartbeatReportIsRedundant(polledHeartbeats.get(gatewayId), heartbeat, Date.now())) return;
      await store.fleetRegistry.recordHeartbeat(gatewayId, heartbeat);
    },
    log,
  };
}

export function buildGatewayHeartbeatPollerDeps(
  store: PlatformStateStore,
  log: (msg: string) => void,
  privateKey: string,
  informer: FleetInformer,
): GatewayHeartbeatPollerDeps {
  const recoverVm = createBackgroundGatewayRecovery(
    (gatewayId) => runGatewayRuntimeExclusive(async () => { await vmGatewayRuntimeRef.current?.recoverUnreachable(gatewayId); }),
    log,
  );
  return {
    ...buildHeartbeatPollerCoreDeps({ store, informer }, log, privateKey),
    listActiveMigrations: () => store.journal.operations.listByKind("migrate-user", ["pending", "running"]),
    ownsEviction: async (gatewayId: string) => {
      const stored = informer.gateways()?.find((root) => root.gatewayId === gatewayId) ??
        await store.gateways.roots.get(gatewayId);
      const root = stored === null ? null : projectGatewayDesiredRootForGateway(stored, gatewayId);
      return root !== null && root.gatewayClass !== "shared";
    },
    evictSlug: async (gatewayId: string, slug: string) => {
      if ((await store.fleetRegistry.get(gatewayId)) === null) return;
      await callUnmountRpc(store, {
        privateKey,
        gatewayId,
        slug,
        log,
        tag: "evict",
      });
    },
    onUnreachable: async (gatewayId: string) => {
      const gateway = await readDesiredRoot(store, gatewayId) as DurableGateway | null;
      if (gateway?.desiredStatus === "running" && gateway.gatewayClass === "isolated") recoverVm(gatewayId);
      if (await shouldReconcileDisposablePrelaunch(store, gateway)) {
        requestReconcileTickRef.fire?.(gatewayId);
      }
    },
  };
}

export function heartbeatPollInstanceIds(records: readonly FleetRegistryRecord[], paused: ReadonlySet<string>): string[] {
  return records.filter(record => {
    const parked = record.runtime === "gce-vm" && paused.has(record.gatewayId) &&
      (record.vm?.status === "SUSPENDED" || record.vm?.status === "TERMINATED");
    return record.lifecycle !== "failed" && !parked;
  }).map(record => record.gatewayId);
}

function controllerTaskComposition(): ControllerTaskComposition<ControllerDeps> {
  return {
    namespace: NAMESPACE,
    log,
    logger,
    httpPort: HTTP_PORT,
    heartbeatPollMs: GATEWAY_HEARTBEAT_POLL_MS,
    helmRecoveryStaleMs: HELM_RECOVERY_STALE_MS,
    helmRecoverySweepMs: HELM_RECOVERY_SWEEP_MS,
    gatewayVmSpec: GATEWAY_VM_SPEC,
    vmEnvironment: VM_ENVIRONMENT,
    environmentSettings: ENVIRONMENT_SETTINGS,
    centralReleaseRouteDeps: CENTRAL_RELEASE_ROUTE_DEPS,
    requireEnv,
    startReconciler,
    requestImmediateReconcileTick: (gatewayId) => requestReconcileTickRef.fireImmediate?.(gatewayId),
    startOperationWorker,
    startOperationQueueDrain,
    verifySharedStores: (proof, commit) => verifySharedStoreCustody(agentStoreAdminCells(), proof, commit),
    buildGatewayHeartbeatPollerDeps,
    createMigrationClientUser,
    buildStrandedSourceGateway,
    resolveGatewayFleetUrl,
    createGatewayComputeClient,
    migrationIdForOperation,
    isRecoverableGatewayRelease,
    gatewayRuntimeMutationAllowed,
    observeEphemeralNodeWithCompute,
    createUserHomeServices,
    buildUserSignInHosts,
    cleanupUncommittedSharedRebuildStores: (scope) => cleanupUncommittedSharedRebuildStores(agentStoreAdminCells(), scope),
  };
}

function startControllerHttpServer(input: ControllerBackgroundTasksInput<ControllerDeps>): ControllerStopper {
  return startControllerHttpServerTask(controllerTaskComposition(), input);
}

function startLeaderBackgroundTasks(input: ControllerBackgroundTasksInput<ControllerDeps>): ControllerStopper[] {
  return startLeaderBackgroundTasksTask(controllerTaskComposition(), input);
}

export function startControllerBackgroundTasks(input: ControllerBackgroundTasksInput<ControllerDeps>): ControllerStopper[] {
  return startControllerTasks(controllerTaskComposition(), input);
}

function createControllerShutdown(
  stoppers: ReadonlyArray<ControllerStopper>,
  log: (msg: string) => void,
): () => void {
  return () => {
    log("[glm-controller] shutdown signal — stopping subscribers");
    for (const stop of stoppers) stop();
    process.exit(0);
  };
}

interface ControllerRuntime {
  deps: ControllerDeps;
  fleetControllerPrivateKey: string;
  chartFingerprint: string;
  k8sClient?: K8sApiClient;
  k8sCacheRef: { current?: FleetK8sInformerCache };
}

function fleetPodUrl(ip: string): string {
  const host = ip.includes(":") ? `[${ip}]` : ip;
  return `http://${host}:${FLEET_CONTROLLER_PORT}`;
}

function progressJournalDeps(store: PlatformStateStore, logFn: (message: string) => void): ProgressJournalDeps {
  return { store, log: logFn };
}

type ObservedSurgeArtifact = { payload: ReleasePayload; image: ReturnType<typeof gatewayImageIn> };

function surgeBuildMatches(source: ObservedSurgeArtifact | null, target: ObservedSurgeArtifact | null,
  healthyBuild: string | null | undefined, { sourcePod, targetPod }: { sourcePod: SurgePod; targetPod: SurgePod }): boolean {
  if (!source || !target) return false;
  const familyDigest = immutableImageDigest(source.payload.imageTag);
  const sourceDigest = immutableImageDigest(source.image?.imageTag);
  const targetDigest = immutableImageDigest(target.image?.imageTag);
  return [
    source.payload.openclawSourceSha, source.payload.openclawSourceSha === target.payload.openclawSourceSha,
    source.payload.openclawSourceSha === healthyBuild, familyDigest,
    familyDigest === immutableImageDigest(target.payload.imageTag), sourceDigest, sourceDigest === targetDigest,
    sourcePod.gatewayContainerRunning, sourceDigest === immutableImageDigest(sourcePod.image),
    targetDigest, targetPod.gatewayContainerRunning, targetDigest === immutableImageDigest(targetPod.image),
  ].every(Boolean);
}

async function assertVerifiedSurgeOpenClawBuild(
  store: GatewayStateReader & Pick<PlatformStateStore, "journal" | "transaction">,
  input: { gatewayId: string; sourcePod: SurgePod; targetPod: SurgePod },
): Promise<void> {
  const { gatewayId, sourcePod, targetPod } = input;
  const root = await store.gateways.roots.get(gatewayId);
  const [source, target, runtime] = await Promise.all([
    readGatewayArtifactInStore(store, gatewayId, root?.liveRelease ?? null),
    readGatewayArtifactInStore(store, gatewayId, root?.desiredRelease ?? null),
    store.fleetRegistry.get(gatewayId),
  ]);
  const live = source ? { payload: source, image: root && gatewayImageIn(root, source) } : null;
  const intended = target ? { payload: target, image: root && gatewayImageIn(root, target) } : null;
  const sameBuild = surgeBuildMatches(live, intended, runtime?.openclawHealthyBuild, { sourcePod, targetPod });
  if (!sameBuild && !await recoveredSharedSurgeBuildMatches(store, {
    root, target, healthyBuild: runtime?.openclawHealthyBuild, sourcePod, targetPod,
  })) {
    throw new Error("Surge handoff requires the same verified OpenClaw build on source and target. Placement otherwise requires durable rebuild.");
  }
}

function buildSurgeHandoffDeps(input: {
  store: PlatformStateStore;
  runKubectl: KubectlSubprocess;
  privateKey: string;
}): SurgeUserHandoffDeps {
  const { store, runKubectl, privateKey } = input;
  return {
    ...createSurgePodTransport({
      privateKey,
      log,
    }),
    recordMigrationProgress: ({ gatewayId, uid, event }) =>
      journalHandoffProgress(progressJournalDeps(store, log), { gatewayId, uid }, event),
    listPods: createSurgeEndpointLister({
      readRuntimeDoc: (gatewayId) => store.fleetRegistry.get(gatewayId),
      listPods: (gatewayId) => listSurgePods(runKubectl, NAMESPACE, gatewayId),
      readVmReady: createVmReadinessProbe({
        port: FLEET_CONTROLLER_PORT,
        timeoutMs: GATEWAY_HEALTH_TIMEOUT_MS,
        log,
      }),
    }),
    deleteCancelledTarget: ({ pod }) => deleteCancelledSurgePod(runKubectl, NAMESPACE, pod),
    deleteCrashLoopingPod: ({ pod }) => deleteSurgePod(runKubectl, NAMESPACE, pod),
    claimCrashLoopEviction: ({ gatewayId, imageTag, pod }) =>
      claimCrashLoopEviction(store, { gatewayId, imageTag, pod, now: Date.now() }),
    readAssignments: (gatewayId, liveRoster) =>
      readSurgeAssignments({ store, gatewayId, ...(liveRoster ? { liveRoster } : {}), now: Date.now(), log }),
    assertLiveHandoffBuild: request => assertVerifiedSurgeOpenClawBuild(store, request),
    readSystemConfigCommit: (pod) => readPodSystemConfigCommit(runKubectl, NAMESPACE, pod),
    markSharedSurgeForwardRecovery: (assignment) => markSharedSurgeForwardRecovery({ store, log }, assignment),
    rebindSharedSurgeForwardRecovery: (assignment) => rebindSharedSurgeForwardRecovery({ store, log }, assignment),
    markAssignment: (assignment) => markAssignmentState({ store, log }, assignment),
    recheckGatewayLater: requestGatewayRecheck,
    readOwnerOperation: async (operationId) => {
      const record = await store.journal.operations.get(operationId);
      if (record === null) return null;
      const operation = operationFromRecord(record);
      return { status: operation.status, sourceRecoveryPending: schedulerHandoffAwaitingRelease(operation) };
    },
    log,
  };
}

function buildNativeReturnTargetRetirementVerifier(store: PlatformStateStore, kubeOps: KubeOps) {
  const verifyRetired = createAgentStoreCredentialRetirementVerifier(agentStoreAdminCells());
  return createNativeReturnTargetRetirementVerifier({
    store,
    credentialsRetired: async (gatewayId, assertCurrent) => {
      const agentStoreShardId = await resolveStoredGatewayAgentStoreShardId(store, gatewayId);
      return verifyRetired(gatewayId, assertCurrent, { agentStoreShardId });
    },
    runtimeAbsent: async gatewayId => {
      if (!await retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, gatewayId, deploymentNameForInstance(gatewayId))) return false;
      const pvc = await spawnKubectl(["-n", NAMESPACE, "get", `pvc/octogee-gateway-${gatewayId}-data`, "--ignore-not-found=true", "-o", "name"]);
      if (pvc.code !== 0) throw new Error("native return recovery could not inspect retired Shared home storage");
      return !pvc.stdout.trim();
    },
  });
}

function buildNativeReturnSourceRecoveryOwner(store: PlatformStateStore, kubeOps: KubeOps, privateKey: string, prepareMigrationAgentStores: PrepareMigrationAgentStores) {
  return createNativeReturnSourceRecoveryOwner({
    store, now: Date.now, log, prepareSourceStores: prepareMigrationAgentStores,
    verifyRetiredTarget: buildNativeReturnTargetRetirementVerifier(store, kubeOps),
    releaseSourceHold: input => releaseNativeReturnSourceRecoveryHold({ store, vm: createGatewayComputeClient(store, log), now: Date.now,
      wait: ms => new Promise(resolve => setTimeout(resolve, ms)) }, input),
    sourceClient: async (gatewayId, authority) => {
      const url = await resolveGatewayFleetUrl(store, gatewayId);
      return createMigrationClientUser(store, privateKey, log,
        (id, slug) => prepareMigrationAgentStores(id, slug, authority))(id => {
          if (id !== gatewayId) throw new Error("native return recovery source transport changed");
          return url;
        });
    },
  });
}

function buildAbandonedNativeSchedulerRecovery(store: PlatformStateStore, kubeOps: KubeOps, logFn: (msg: string) => void) {
  const vm = createGatewayComputeClient(store, logFn);
  const { provider } = createUserHomeServices(store, logFn);
  return createAbandonedNativeSchedulerRecovery({
    store,
    verifyRetiredTarget: buildNativeReturnTargetRetirementVerifier(store, kubeOps),
    oldSourceAbsent: async gatewayId => {
      if (!await retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, gatewayId, deploymentNameForInstance(gatewayId))) return false;
      return !await vm.findByLabels({ "octogee-gateway-id": gatewayId, "octogee-environment": VM_ENVIRONMENT });
    },
    verifyVm: async (recorded, input) => {
      const [instance, home] = await Promise.all([vm.describe(recorded.instanceName, recorded.zone), provider.readDisk(recorded.homeSource)]);
      const instancePath = `projects/${home.projectId}/zones/${recorded.zone}/instances/${recorded.instanceName}`;
      return instance?.instanceId === recorded.instanceId && instance.gatewayId === input.fromGatewayId &&
        instance.internalIp === recorded.internalIp && instance.status === "RUNNING" &&
        instance.metadata["octogee-owner-uid"] === input.uid && home.ownerUid === input.uid.toLowerCase() &&
        home.id === recorded.homeId && home.users?.length === 1 && home.users[0].endsWith(instancePath);
    },
  });
}

function createBootUpgradeJournal(store: PlatformStateStore): VmGatewayRuntimeDeps["journalBootUpgrade"] {
  return async (input, work) => {
    const assertAuthority = () => withGatewayRuntimeMutation(store, input.gatewayId, async (transaction) => {
      const authorization = await readGatewayAuthorizationInStore(transaction, input.gatewayId);
      if (authorization?.gateway.desiredStatus !== "running" || authorization.config.ownerUid !== input.ownerUid) throw new Error("gateway is no longer starting for this computer owner");
    });
    await runNormalFleetMutation(store, {
      actor: "cowboy", forced: false, what: "upgrade-builder-boot", why: "Use the current VM image on boot while retaining the user home",
      target: { gatewayId: input.gatewayId }, preActionStatus: { instanceId: input.instanceId }, mutation: { imageId: input.imageId },
      action: () => work(assertAuthority),
    });
  };
}

function agentStoreCells(): AgentStoreCellRegistry {
  return createAgentStoreCellRegistryFromEnv(process.env, { requireClientDsns: true });
}

function agentStoreAdminCells(): AgentStoreCellRegistry {
  return createAgentStoreCellRegistryFromEnv(process.env, { requireClientDsns: false });
}

type ControllerProvisioningGit = GatewayGitKeyRelease & Partial<Pick<ProvisioningServiceClient, "initializeSharedSystemConfig">>;

interface ControllerRuntimeSeams {
  readSizingKey: SizingKeyReader;
  accounts: UserAccountReader;
  documents: UserDocuments;
  provisioning: ErasureProvisioning | null;
  gatewayGitKeys: ControllerProvisioningGit | null;
}

function provisioningSeams(runtime: ProvisioningServiceRuntime | null): Pick<ControllerRuntimeSeams, "provisioning" | "gatewayGitKeys"> {
  return { provisioning: runtime?.sync ?? null, gatewayGitKeys: runtime?.client ?? null };
}

async function assertNativeSharedHandoffAllowed(store: PlatformStateStore, uid: string) {
  if (await nativeReturnSharedStoreHandoffDenied(store, uid)) throw new Error("Held Native source remains excluded from Shared store handoff");
}

async function readOptionalSourceSecret(secretName: string) {
  try {
    return await readSecretWithLabels(secretName);
  } catch (err) {
    if (isSecretNotFound(err)) return null;
    throw err;
  }
}

async function createControllerRuntime(
  store: PlatformStateStore,
  createHostingCleanup: ControllerProduct["createHostingCleanup"],
  userLifecycle: ProductUserLifecycle | null,
  { accounts, documents, provisioning, gatewayGitKeys, readSizingKey }: ControllerRuntimeSeams,
): Promise<ControllerRuntime> {
  const runKubectl: KubectlSubprocess = (args, opts) => spawnKubectl(args, opts);
  const inClusterK8sConfig = loadInClusterK8sConfig();
  const k8sClient = inClusterK8sConfig ? createK8sApiClient(createNodeK8sTransport(inClusterK8sConfig)) : undefined;
  const k8sCacheRef: { current?: FleetK8sInformerCache } = {};
  const authSecretEnsurer = createAuthSecretEnsurer({ runKubectl, randomTokenHex: defaultRandomTokenHex, log });
  const agentStore = agentStoreCells();
  const provisionAgentStoreCredentials = createAgentStoreCredentialProvisioner(agentStore);
  const { ensureGatewayAuthSecret, ensureGatewayCredentials } = createGatewayCredentialEnsurers({
    auth: authSecretEnsurer,
    readGateway: (gatewayId) => readDesiredRoot(store, gatewayId),
    readUser: (uid) => store.users.records.get(uid),
    provisionAgentStore: provisionAgentStoreCredentials,
    runKubectl,
    resolveAgentStoreClientDsn: (shardId) => agentStore.resolveClientDsn(shardId),
  });
  const prepareMigrationAgentStores = createMigrationAgentStorePreparer({
    readGateway: gatewayId => readDesiredRoot(store, gatewayId),
    readUserBySlug: async slug => {
      const userRecord = await store.users.records.findBySlug(slug);
      if (userRecord === null) throw new Error(`Agent-store handoff requires one user for slug ${slug}`);
      return { uid: userRecord.uid, slug, ...(userRecord.agentStoreShardId != null ? { agentStoreShardId: userRecord.agentStoreShardId } : {}) };
    },
    ensureCredentials: gatewayId => ensureGatewayCredentials({ namespace: NAMESPACE, gatewayId }),
    assertSharedHandoffAllowed: uid => assertNativeSharedHandoffAllowed(store, uid),
    transferOwnership: createAgentStoreOwnershipTransferer(agentStore, userRecord => readUserAgentStoreInventory(store.users.agentStores, userRecord.uid)),
  });
  const serviceAccountEnsurer = createGatewayServiceAccountEnsurer({
    runKubectl,
    log,
  });
  const modelKeySecretEnsurer = createGatewayModelKeySecretEnsurer({
    runKubectl,
    readSourceSecret: readOptionalSourceSecret,
    log,
  });
  const modelKeySourceIssuer = createGatewayModelKeySourceIssuer({
    readSourceSecret: readOptionalSourceSecret,
    writeSourceSecret: async ({ name, value, labels }) => {
      await writeSecret({ name, value, labels });
    },
    deleteSourceSecret: deleteSecret,
    backend: createConfiguredGatewayModelKeyIssuerBackend(process.env),
    log,
  });
  const clusterHelm =
    process.env.HELM_RUNNER_MODE === "stub"
      ? createLoggingHelmRunner(log)
      : createHelmSubprocessRunner({
          runHelm: spawnHelm,
          log,
          ensureAuthSecret: ensureGatewayCredentials,
          ensureServiceAccount: serviceAccountEnsurer.ensureServiceAccount,
          runKubectl,
          ...(k8sClient ? { k8sClient } : {}),
          getK8sCache: () => k8sCacheRef.current,
        });
  const vmRuntime = GATEWAY_VM_SPEC
    ? createVmGatewayRuntime({
      store,
      namespace: NAMESPACE,
      environment: VM_ENVIRONMENT,
      runHelm: spawnHelm,
      runKubectl,
      vm: createGatewayComputeClient(store, log),
      vmSpec: GATEWAY_VM_SPEC,
      disposableParking: resolveIsolatedParking(process.env),
      computeProjectId: gatewayComputeProjectId(),
      bridgeServiceName: process.env.GATEWAY_VM_BRIDGE_SERVICE ?? "octogee-vm-bridge",
      hostAliasNames: GATEWAY_VM_HOST_ALIASES.map((service) => `${service}.${NAMESPACE}.svc.cluster.local`),
      kubernetes: {
        apiHost: requireEnv("GATEWAY_VM_KUBERNETES_API_HOST", "gateway VMs need the cluster's private control-plane endpoint for TokenReview"),
        apiPort: process.env.GATEWAY_VM_KUBERNETES_API_PORT ?? "443",
        caCert: readFileSync(process.env.GATEWAY_VM_KUBERNETES_CA_PATH ?? "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt", "utf8"),
      },
      routesConfigMap: process.env.GATEWAY_VM_ROUTES_CONFIGMAP ?? "octogee-vm-routes",
      ensureAuthSecret: ensureGatewayCredentials,
      readDesiredStatus: async (gatewayId) => (await readDesiredRoot(store, gatewayId))?.desiredStatus ?? null,
      journalBootUpgrade: createBootUpgradeJournal(store),
      wait: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
      onVmRuntimeSettled: (gatewayId) => convergeSettledVm(gatewayId),
      onVmDeploymentPublished: (gatewayId) => convergeSettledVm(gatewayId),
      now: () => Date.now(),
      log,
    })
    : null;
  vmGatewayRuntimeRef.current = vmRuntime ?? undefined;
  const helm = vmRuntime
    ? createRuntimeDispatchingHelmRunner({
        cluster: clusterHelm,
        vm: vmRuntime,
        isVmGateway: (gatewayId) => isVmGateway(store, gatewayId),
      })
    : clusterHelm;
  const kubeOps =
    process.env.KUBE_OPS_MODE === "stub"
      ? createLoggingKubeOps(log)
      : createKubeSubprocessRunner({ runKubectl, log });
  const syncEdgeIngressForGateways = (gateways: ReadonlyArray<FleetGateway>, signal?: AbortSignal) =>
    syncEdgeIngress({
      runKubectl,
      ...(k8sClient ? { k8sClient } : {}),
      getK8sCache: () => k8sCacheRef.current,
      ingressName: GATEWAY_EDGE_INGRESS_NAME,
      namespace: NAMESPACE,
      baseRoutesConfigMap: EDGE_ROUTES_CONFIGMAP,
      apiHost: GATEWAY_EDGE_INGRESS_HOST,
      previewHost: PREVIEW_INGRESS_HOST,
      gatewayEdgePort: GATEWAY_EDGE_PORT,
      previewPort: PREVIEW_PORT,
      desiredGateways: gateways,
      fieldManager: EDGE_INGRESS_FIELD_MANAGER,
      log,
      ...(signal ? { signal } : {}),
    }).then(() => undefined);

  const chartFingerprint = computeChartFingerprint(GATEWAY_CHART);
  const resolveApiServerEgressCidrs = createCachedApiServerEgressResolver(
    (args) => spawnKubectl(args),
    log,
  );
  const prepareGatewayConfig =
    createGatewayRuntimeConfigPreparer(resolveApiServerEgressCidrs);

  const handlerSyncFleetIngress = async () =>
    syncEdgeIngressForGateways(await readDurableServingFleetGateways(store));

  const fleetControllerPrivateKey = requireEnv(
    "FLEET_CONTROLLER_PRIVATE_KEY",
    "migrate-customer, deprovision-customer, and operator eviction RPCs require the controller signing key",
  );
  const surgeHandoffDeps = buildSurgeHandoffDeps({
    store,
    runKubectl,
    privateKey: fleetControllerPrivateKey,
  });

  const runGatewayConvergence = (gatewayIds?: readonly string[]) =>
    runGatewayConvergencePass({
      store,
      assertVmPauseNotPending: vmRuntime?.assertVmPauseNotPending,
      pauseVm: vmRuntime?.pauseVm,
      resumeVm: vmRuntime?.resumeVm,
      helm,
      kubeOps,
      chartFingerprint,
      prepareGatewayConfig,
      readRebuildTargetHealth: surgeHandoffDeps.readPodHealth,
      reconcileSurgeHandoff: (input) => reconcileSurgeUserHandoff(surgeHandoffDeps, input),
      ensureIsolatedPodHome: (input) => ensureIsolatedPodHome({ runKubectl, namespace: NAMESPACE, log }, input),
      log,
    }, gatewayIds);
  const convergeGateways = serializeGatewayConvergence(runGatewayConvergence);
  const convergeSettledVm = convergeAfterVmRuntimeChange(convergeGateways, log);
  const nativeReturnRecovery = buildNativeReturnSourceRecoveryOwner(store, kubeOps, fleetControllerPrivateKey, prepareMigrationAgentStores);
  const handlers = await buildHandlers(documents, log, helm, kubeOps, {
    syncFleetIngress: handlerSyncFleetIngress, privateKey: fleetControllerPrivateKey,
    modelKeySourceIssuer, prepareGatewayConfig, chartFingerprint,
    runRuntimeRecovery: convergeGateways.runExclusive,
    prepareMigrationAgentStores, nativeReturnRecovery, store, readSizingKey,
    deleteHostingSites: createHostingCleanup?.(log),
    userLifecycle,
    accounts,
    provisioning,
    gatewayGitKeys,
  });

  const deps: ControllerDeps = {
    store,
    helm,
    kubeOps,
    modelKeySourceIssuer,
    modelKeySecretEnsurer,
    restartGatewayDeployment: createGatewayDeploymentRestarter(store,runKubectl, log),
    handlers,
    heldNativeReturnRepairAvailable: false,
    requestNativeReturnSourceRecovery: nativeReturnRecovery.request,
    log,
    syncFleetIngress: syncEdgeIngressForGateways,
    convergeGateways,
    reconcileSafetyRefreshMs: RECONCILE_SAFETY_REFRESH_MS_DEFAULT,
    chartFingerprint,
    ensureGatewayAuthSecret,
    startDisruptionObserver: () => startDisruptionObserver({
      store,
      runKubectl,
      environment: ENVIRONMENT_SETTINGS.name,
      cluster: ENVIRONMENT_SETTINGS.clusterName,
      namespace: NAMESPACE,
      intervalMs: DISRUPTION_OBSERVER_MS,
      log,
    }),
  };

  return { deps, fleetControllerPrivateKey, chartFingerprint, ...(k8sClient ? { k8sClient } : {}), k8sCacheRef };
}

type HostingCleanup = NonNullable<NukeCloudDeps["deleteHostingSites"]>;

export interface HeldNativeOfflineSourceBackend {
  readers: NativeReturnBackupReaders;
  observeStoppedOriginal(selection: HeldNativeReturnSelection): Promise<HeldNativeStoppedOriginalWitness>;
  observeOriginalRestart?(selection: HeldNativeReturnSelection): Promise<HeldNativeOriginalRestartWitness>;
  stageAlternateSource: ReconcileHeldNativeOfflineSource<NativeReturnVerifiedBackup>;
}

export type { NativeRecoveryComposition } from "./lib/native-recovery-composition.js";

export interface ControllerProduct {
  createHostingCleanup?: (log: (message: string) => void) => HostingCleanup;
  userLifecycle: ProductUserLifecycleFactory | null;
  addAdminRoutes?: ProductAdminRoutes;
  userAccounts?: (store: PlatformStateStore) => UserAccounts;
  accountReader?: (store: PlatformStateStore) => UserAccountReader;
  userDocuments?: (store: PlatformStateStore) => UserDocuments;
  userDirectory?: (store: PlatformStateStore) => AdminUserDirectorySource;
  userSpend?: (store: PlatformStateStore) => AdminUserSpendDeps;
  adminUserDetail?: (store: PlatformStateStore) => AdminUserProductDetail;
  adminIdentity?: IdentityProvider;
  userPolicyInputs?: (store: PlatformStateStore, log: (message: string) => void) => UserPolicyInputsSource;
  placement?: PlacementProductFactory;
  startProjection?: (deps: {
    store: PlatformStateStore;
    log: (message: string) => void;
  }) => ControllerStopper;
  provisioningProjection?: ProvisioningProjectionFactory;
}

export function resolveAdminIdentity(
  productAdminIdentity: IdentityProvider | undefined,
  env: Record<string, string | undefined>,
): IdentityProvider {
  return combineIdentityProviders(
    [
      productAdminIdentity ?? oidcIdentityFromEnvironment(env),
      googleIdentityFromEnvironment(env),
      operatorKeyIdentityFromEnvironment(env),
    ].filter((provider): provider is IdentityProvider => provider != null),
  );
}

export function controllerUserSeams(
  product: ControllerProduct,
  store: PlatformStateStore,
  log: (message: string) => void,
) {
  const agentStoreCells = resolveAgentStoreCellAllocationFromEnv(process.env);
  return {
    userAccounts: product.userAccounts?.(store) ?? platformStateUserAccounts(store, { agentStoreCells }),
    accounts: product.accountReader?.(store) ?? platformStateUserAccountReader(store),
    documents: product.userDocuments?.(store) ?? platformStateUserDocuments(store),
    userDirectory: product.userDirectory?.(store) ?? noAdminUserDirectorySource,
    userSpend: product.userSpend?.(store) ?? null,
    adminUserDetail: product.adminUserDetail?.(store),
    policyInputs: product.userPolicyInputs?.(store, log) ?? noUserPolicyInputs,
  };
}

function createUserLifecycle(
  product: ControllerProduct,
  store: PlatformStateStore,
): ProductUserLifecycle | null {
  if (product.userLifecycle === null) {
    log("[glm-controller] user lifecycle: platform only, no product erasure or suspension steps");
    return null;
  }
  log("[glm-controller] user lifecycle: product steps installed");
  return product.userLifecycle({ store, log });
}

export async function main(product: ControllerProduct): Promise<void> {
  installDefaultUserEntitlements();
  const controllerStartedAt = Date.now();
  const store = platformStateStoreFromEnvironment({
    applicationName: "glm-controller",
    logger,
  });
  const userLifecycle = createUserLifecycle(product, store);
  const agentStoreCells = resolveAgentStoreCellAllocationFromEnv(process.env);
  const { userAccounts, accounts, documents, userDirectory, userSpend, adminUserDetail, policyInputs } = controllerUserSeams(product, store, log);
  const sizing = controllerSizingReaders(documents, process.env);
  const provisioning = createProvisioningServiceRuntime({
    env: process.env,
    store,
    documents,
    projection: product.provisioningProjection,
    log,
  });
  const { deps, fleetControllerPrivateKey, chartFingerprint, k8sClient, k8sCacheRef } =
    await createControllerRuntime(store, product.createHostingCleanup, userLifecycle, {
      accounts, documents, readSizingKey: sizing.readSizingKey, ...provisioningSeams(provisioning),
    });

  log(
    `[glm-controller] boot sha=${process.env.BUILD_SHA ?? "unknown"} oc=${process.env.OPENCLAW_VERSION ?? "n/a"} fork=${process.env.OPENCLAW_FORK_SHA ?? "n/a"} node=${process.version} — namespace=${NAMESPACE} gatewayChart=${GATEWAY_CHART} chartFingerprint=${chartFingerprint.slice(0, 12)} chartDriftPolicy=release-gated valuesFile=${GATEWAY_VALUES_FILE}`,
  );

  const platformArtifact = platformGatewayArtifactFromEnvironment();
  const adminIdentity = resolveAdminIdentity(product.adminIdentity, process.env);
  setProvisioningMetricsSource(provisioning?.renderMetrics ?? null);

  const leaderConfig = createLeaderElectionConfigFromEnv(process.env, NAMESPACE);
  let activeLeaderStoppers: ControllerStopper[] = [];
  const stopLeaderTasks = () => {
    const toStop = activeLeaderStoppers;
    activeLeaderStoppers = [];
    for (const stop of toStop) stop();
  };

  const baseTaskDeps: ControllerBackgroundTasksInput<ControllerDeps> = {
    addProductAdminRoutes: product.addAdminRoutes,
    adminIdentity,
    policyInputs,
    placement: product.placement,
    sizing,
    suspendSignIn: (uid) => userLifecycle?.suspension.suspendSignIn(uid) ?? Promise.resolve(),
    deps,
    helm: deps.helm,
    fleetControllerPrivateKey,
    platformArtifact,
    controllerStartedAt,
    readInstalledSharedRelease: installedSharedReleaseReader(currentGatewaySettings(chartFingerprint), deps.helm, log),
    userAccounts,
    agentStoreCells,
    discoverDeletionProductContext: userLifecycle?.discover,
    productAdminUserDetail: adminUserDetail,
    accounts,
    userDirectory,
    userSpend,
    provisioning,
    ...(k8sClient ? { k8sClient } : {}),
    k8sCacheRef,
  };

  const beginLeading = async (signal: AbortSignal): Promise<void> => {
    stopLeaderTasks();
    if (signal.aborted) return;
    const leadershipStartedAt = Date.now();
    await bootstrapGlmGateways(deps);
    if (signal.aborted) return;
    await writePlatformReleaseRecord({
      store: deps.store,
      artifact: platformArtifact,
      now: () => Date.now(),
      log,
    });
    if (signal.aborted) return;

    resumeOrphanedRunningOps({
      store: deps.store,
      log,
      resumableKinds: RESUMABLE_OP_KINDS,
      resumableOperation: operationIsRestartResumable,
      redrive: (op) => reAdoptAndRunOperation(op, deps),
    }).catch((err) =>
      log(
        `[glm-controller] ⚠ resume-orphaned-ops sweep failed: ${err instanceof Error ? err.message : String(err)}`,
      ),
    );

    try {
      await recoverControllerOrphanedOperations({
        store: deps.store,
        log,
        now: () => Date.now(),
        controllerStartedAt: leadershipStartedAt,
      });
    } catch (err) {
      log(
        `[glm-controller] ⚠ boot orphan recovery failed; the stuck-op reaper recovers them after its budget: ${err instanceof Error ? err.message : String(err)}`,
      );
    }
    if (signal.aborted) return;

    const leaderStoppers = startLeaderBackgroundTasks({
      ...baseTaskDeps,
      controllerStartedAt: leadershipStartedAt,
      signal,
    });
    if (provisioning) leaderStoppers.push(provisioning.start());
    leaderStoppers.push(startSharedGatewayRetirementLoop({ store: deps.store, gatewayGitKeys: provisioning?.client ?? null, log }));
    if (product.startProjection) leaderStoppers.push(product.startProjection({ store: deps.store, log }));
    if (signal.aborted) {
      for (const stop of leaderStoppers) stop();
      return;
    }
    activeLeaderStoppers = leaderStoppers;
  };

  const elector = leaderConfig.enabled && k8sClient
    ? createLeaseLeaderElector({
        client: k8sClient,
        namespace: leaderConfig.namespace,
        leaseName: leaderConfig.leaseName,
        identity: leaderConfig.identity,
        leaseDurationSeconds: leaderConfig.leaseDurationSeconds,
        renewDeadlineSeconds: leaderConfig.renewDeadlineSeconds,
        retryPeriodMs: leaderConfig.retryPeriodMs,
        log,
        onStartedLeading: beginLeading,
        onStoppedLeading: stopLeaderTasks,
      })
    : null;

  const stopHttp = startControllerHttpServer({
    ...baseTaskDeps,
    ...(elector ? { leaderStatus: () => elector.getStatus() } : {}),
  });

  if (elector) {
    log(
      `[glm-controller] leader election enabled lease=${leaderConfig.leaseName} identity=${leaderConfig.identity} duration=${leaderConfig.leaseDurationSeconds}s renewDeadline=${leaderConfig.renewDeadlineSeconds}s retryPeriod=${leaderConfig.retryPeriodMs}ms`,
    );
    elector.start();
    const shutdown = () => {
      log("[glm-controller] shutdown signal — releasing leader lease and stopping subscribers");
      stopHttp();
      void elector.stop().finally(() => {
        stopLeaderTasks();
        policyInputs.stop();
        process.exit(0);
      });
    };
    process.on("SIGTERM", shutdown);
    process.on("SIGINT", shutdown);
    return;
  }

  const singleInstanceAbort = new AbortController();
  await beginLeading(singleInstanceAbort.signal);
  const shutdown = createControllerShutdown(
    [
      () => singleInstanceAbort.abort(new Error("controller shutting down")),
      stopHttp,
      stopLeaderTasks,
      policyInputs.stop,
    ],
    log,
  );
  process.on("SIGTERM", shutdown);
  process.on("SIGINT", shutdown);
}

export async function bootstrapGlmGateways(deps: ControllerDeps): Promise<void> {
  deps.log("[glm-controller] legacy Helm bootstrap disabled; durable roots and revisions own recovery");
}

function retainedSourceRunner(store: PlatformStateStore, context: RetainedSourceContext) {
  const artifact = platformGatewayArtifactFromEnvironment();
  const digest = artifact.imageTag.split('@')[1];
  if (!digest) throw new Error('retained source helper image has no digest');
  return createRetainedSourceTransfer({store,namespace:NAMESPACE,image:`${artifact.imageRepository}@${digest}`,runCommand:createSubprocessCommandRunner(),now:Date.now},context);
}

async function cleanupRetainedSource(store: PlatformStateStore, privateKey:string, context:RetainedSourceContext): Promise<void> {
  await abortRetainedSourceImport({store,namespace:NAMESPACE,privateKey,fleetControllerPort:FLEET_CONTROLLER_PORT,resolveGatewayUrl:()=>'',resolveGatewayVm:transportId=>readGatewayVmAddress(store,transportId),retainedSource:retainedSourceRunner(store,context)}, {migrationId:context.state.migrationId,slug:context.state.slug,toGatewayId:context.state.targetGatewayId});
}

function buildStrandedSourceGateway(store: PlatformStateStore, client: ReturnType<typeof createMigrationClientUser>) {
  return strandedSourceGatewayCalls({
    store,
    clientFor: async (gatewayId) => {
      const url = await resolveGatewayFleetUrl(store, gatewayId);
      return client(() => url);
    },
    migrationIdFor: migrationIdForOperation,
    log,
    now: () => Date.now(),
  });
}

function createMigrationClientUser(
  store: PlatformStateStore,
  privateKey: string,
  logFn: (msg: string) => void,
  prepareAgentStores?: PrepareMigrationAgentStores,
) {
  return (resolveSync: (gatewayId: string) => string, retainedSource?: RetainedSourceContext) => {
    return createMigrationClient({
      privateKey,
      resolveGatewayUrl: resolveSync,
      fetch: fetchFleetMigrationRequest,
      log: logFn,
      prepareAgentStores,
      ...(prepareAgentStores ? { prepareFreshAgentStores: async (authority) => {
        const { uid, gatewayId, slug } = authority;
        await prepareAgentStores(gatewayId, slug, {
          expectedUserUid: uid, freshRuntimeStores: true,
          assertCurrent: async () => {
            const [current, operation] = await Promise.all([
              readUserRestoreAuthoritySnapshot({ store }, { uid, gatewayId, slug }),
              store.journal.operations.get(authority.operationId),
            ]);
            if (!isDeepStrictEqual(current, authority) || operation?.restoreAttempt?.freshRuntimeStores !== true) {
              throw new Error("Fresh runtime store credential authority changed");
            }
          },
        });
      } } : {}),
      resolveTransferAttemptForCleanup: input => readTransferAttemptForCleanup({ store, namespace: NAMESPACE, now: Date.now, runCommand: createSubprocessCommandRunner() }, input),
      transferState: async (request) => {
        if (request.mode === "final" && !prepareAgentStores) throw new Error("Final agent-store transfer requires ownership preparation");
        return createRsyncMigrationTransfer({
        prepareAgentStores,
        ...(retainedSource ? {retainedSource: retainedSourceRunner(store,retainedSource)} : {}),
        store,
        namespace: NAMESPACE,
        privateKey,
        fleetControllerPort: FLEET_CONTROLLER_PORT,
        resolveGatewayUrl: resolveSync,
        resolveGatewayVm: (transportId) => readGatewayVmAddress(store, transportId),
        log: logFn,
      })(request);
      },
    });
  };
}

function readPath(obj: Record<string, unknown> | undefined, dotted: string): unknown {
  let cur: unknown = obj;
  for (const part of dotted.split(".")) {
    if (!cur || typeof cur !== "object") return undefined;
    cur = (cur as Record<string, unknown>)[part];
  }
  return cur;
}

function stringAt(obj: Record<string, unknown> | undefined, dotted: string): string {
  const value = readPath(obj, dotted);
  return typeof value === "string" ? value : "";
}

async function collectMigrationChannelBindings(
  store: Pick<PlatformStateStore, "workspaces">,
  slug: string,
  projects: readonly Stored<WorkspaceProject>[],
): Promise<FleetBrokerChannelBinding[]> {
  const [workspaceChannels, projectChannels] = await Promise.all([
    store.workspaces.channels.list({ workspaceSlug: slug, projectSlug: null }),
    Promise.all(projects.map((project) => store.workspaces.channels.list({ workspaceSlug: slug, projectSlug: project.projectSlug }))),
  ]);
  return [
    ...workspaceChannels.flatMap((channel) =>
      channel.mattermostChannelId === null
        ? []
        : [{ scope: "workspace" as const, kind: channel.kind ?? "general", channelId: channel.mattermostChannelId }]),
    ...projects.flatMap((project, index) =>
      projectChannels[index].flatMap((channel) =>
        channel.mattermostChannelId === null
          ? []
          : [{
              scope: "project" as const,
              projectId: project.projectSlug,
              kind: channel.kind ?? "default",
              channelId: channel.mattermostChannelId,
            }])),
  ];
}

function collectMigrationProjects(projects: readonly Stored<WorkspaceProject>[]): FleetBrokerProjectRestore[] {
  return projects.map((project) => {
    const out: FleetBrokerProjectRestore = { projectSlug: project.projectSlug, giteaRepoName: project.giteaRepoName };
    if (project.giteaRepoId !== undefined) out.giteaRepoId = project.giteaRepoId;
    if (project.provisioningState !== null) out.provisioningState = project.provisioningState;
    const repoSource = projectRepoSourceFromDoc(project.repoSource);
    if (repoSource) out.repoSource = repoSource;
    return out;
  });
}

function migrationProjectCheckoutScope(
  stored: Stored<GatewayRoot> | null,
  gatewayId: string | undefined,
  uid: string,
  slug: string,
): FleetBrokerProjectCheckoutScope {
  if (!gatewayId || stored === null) return "workspace-only";
  const { revision: _revision, ...gatewayData } = stored;
  const root = projectGatewayDesiredRootForGateway(gatewayData, gatewayId);
  if (!root) return "workspace-only";
  if (root.gatewayClass === "shared") return "workspace-and-projects";
  if (root.ownerUid !== uid || root.builderSlug !== slug) {
    return "workspace-only";
  }
  if (
    root.gatewayClass === "isolated" &&
    root.allocation?.kind === "disposable-builder" &&
    root.allocation.claimedByUid === uid
  ) {
    return "workspace-and-projects";
  }
  return "workspace-only";
}

// eslint-disable-next-line complexity -- Mirrors the octogee-api fleet broker snapshot shape.
export async function readMigrationUserSnapshot(
  documents: UserDocuments,
  store: Pick<PlatformStateStore, "secrets" | "gateways" | "users" | "workspaces">,
  uid: string,
  toGatewayId?: string,
): Promise<FleetBrokerUserSnapshot | null> {
  const [userRecord, account] = await Promise.all([store.users.records.get(uid), documents.account(uid)]);
  if (userRecord === null) return null;
  const slug = userRecord.slug;
  if (!slug) return null;
  if (account === undefined) {
    logger.warn("readMigrationUserSnapshot: user account document missing; falling back to empty account metadata", {
      uid,
      slug,
    });
  }
  const data = account ?? {};
  const [workspaceProjects, defaultAgentSecret, agentData, credentialProjection, targetGateway, projectAgents] = await Promise.all([
    store.workspaces.projects.list(slug),
    store.secrets.get(uid, "coachMattermost"),
    documents.agent(uid),
    readByotSnapshotProjection(store.users, uid),
    toGatewayId ? store.gateways.roots.get(toGatewayId) : Promise.resolve(null),
    collectStoredProjectAgentStates(store, uid, slug),
  ]);
  const channels = await collectMigrationChannelBindings(store, slug, workspaceProjects);
  const projectCheckoutScope = migrationProjectCheckoutScope(
    targetGateway,
    toGatewayId,
    uid,
    slug,
  );
  const projects = projectCheckoutScope === "workspace-and-projects"
    ? collectMigrationProjects(workspaceProjects)
    : [];
  const defaultAgentCredential = defaultAgentSecret !== null && defaultAgentSecret.kind === "coach-mattermost" ? defaultAgentSecret : null;
  const name = typeof agentData?.name === "string" ? agentData.name : "";
  const emoji = typeof agentData?.avatarEmoji === "string" ? agentData.avatarEmoji : "";
  const status = userRecord.openclaw.status;
  const entitlements = userEntitlements();
  const planInputs = entitlements.pickInputs(data);
  return {
    ...entitlements.previousImageFields("restore-snapshot", data),
    uid,
    slug,
    contextTemplateKey: entitlements.seedContextTemplateKey(planInputs),
    planInputs,
    gatewayId: userRecord.gateway?.gatewayId ?? "",
    status: status === "provisioning" || status === "complete" ? status : "",
    agentIds: [...userRecord.agents.agentIds],
    repoUrl: userRecord.provisioning.gitRepoUrl ?? "",
    mattermostUserId: userRecord.mattermostUserId,
    customerMmUserId: userRecord.mattermostUserId,
    channels,
    projectCheckoutScope,
    projects,
    projectAgents,
    ownerName: stringAt(data, "displayName") || slug,
    email: stringAt(data, "email"),
    displayName: stringAt(data, "displayName"),
    lastName: stringAt(data, "lastName"),
    photoURL: stringAt(data, "photoURL"),
    persona: userRecord.persona,
    coachToken: defaultAgentCredential?.personalToken ?? null,
    coachMmUserId: defaultAgentCredential?.mattermostUserId ?? null,
    byotActive: credentialProjection.byotActive,
    ...(credentialProjection.systemConfig ? { systemConfig: credentialProjection.systemConfig } : {}),
    ...(name || emoji ? { coachIdentity: { name, emoji } } : {}),
  };
}

// eslint-disable-next-line max-lines-per-function -- Controller dependency assembly is intentionally centralized.
async function buildHandlers(
  documents: UserDocuments,
  logFn: (msg: string) => void,
  helm: HelmRunner,
  kubeOps: KubeOps,
  fleetOps: {
    syncFleetIngress: () => Promise<void>;
    privateKey: string;
    modelKeySourceIssuer: GatewayModelKeySourceIssuer;
    prepareGatewayConfig: <T extends GatewayMutableConfig & { gatewayId: string }>(
      config: T,
    ) => Promise<T>;
    chartFingerprint: string;
    runRuntimeRecovery: (work: () => Promise<void>) => Promise<void>;
    prepareMigrationAgentStores: PrepareMigrationAgentStores;
    nativeReturnRecovery: ReturnType<typeof createNativeReturnSourceRecoveryOwner>;
    readSizingKey: SizingKeyReader;
    reconcileHeldNativeReturn?: MigrateUserDeps["reconcileHeldNativeReturn"];
    reconcileHeldNativeOfflineReturn?: MigrateUserDeps["reconcileHeldNativeOfflineReturn"];
    recoverCompensatingNativeReturn?: MigrateUserDeps["recoverCompensatingNativeReturn"];
    requiresInitialGatewayRelease?: RequiresInitialGatewayRelease;
    checkGatewayRolloutActivation?: GatewayRolloutActivationGuard;
    retirementUninstallPolicy?: GatewayRetirementUninstallPolicy;
    store: PlatformStateStore;
    deleteHostingSites?: HostingCleanup;
    userLifecycle: ProductUserLifecycle | null;
    accounts: UserAccountReader;
    provisioning: ErasureProvisioning | null;
    gatewayGitKeys: ControllerProvisioningGit | null;
  },
): Promise<OperationHandlers> {
  const { privateKey, modelKeySourceIssuer, store, deleteHostingSites, userLifecycle, accounts, provisioning, gatewayGitKeys } = fleetOps;
  if (!privateKey) {
    throw new Error(
      "FLEET_CONTROLLER_PRIVATE_KEY is not set — required for migrate-customer. Refusing to start with stub handlers.",
    );
  }
  const stateDeps: FleetStateDeps = { store, log: logFn };
  const cutoverDeps: CutoverDeps = { ...stateDeps, readSizingKey: fleetOps.readSizingKey };

  const addGateway = createAddGatewayHandler({
    helm,
    kubeOps,
    resolveGatewayRevision: async (gatewayId) => {
      const authorization = await readGatewayAuthorizationInStore(store, gatewayId);
      if (!authorization) return null;
      const gateway = authorization.gateway as DurableGateway;
      const artifact = await readGatewayArtifactInStore(store, gatewayId, gateway.desiredRelease);
      if (!artifact) return null;
      return {
        gatewayId,
        revisionId: gatewayId,
        imageTag: artifact.imageTag,
        gatewayClass: resolveGatewayClass({
          gatewayClass: gateway.gatewayClass ?? undefined,
          profile: gateway.profile ?? undefined,
          imageProfile: gateway.imageProfile ?? undefined,
        }),
      };
    },
    readGatewayHeartbeat: (gatewayId) => readGatewayHeartbeat(store, gatewayId),
    publishGatewayReady: async ({ gatewayId, imageTag }) => {
      await publishPlatformGatewayReady(store, {
        gatewayId,
        imageTag,
        now: Date.now(),
      });
    },
    syncFleetIngress: fleetOps.syncFleetIngress,
    revisionMaterializationTimeoutMs: 120_000,
    helmRenderTimeoutMs: 600_000,
    deploymentReadyTimeoutMs: ADD_GATEWAY_DEPLOYMENT_READY_TIMEOUT_MS,
    heartbeatTimeoutMs: 240_000,
    pollIntervalMs: 5_000,
    now: () => Date.now(),
    wait: (ms) => new Promise((r) => setTimeout(r, ms)),
    log: logFn,
  });

  const recoveryTargetTransport = createSurgePodTransport({ privateKey, log: logFn });
  const probeVmReady = createVmReadinessProbe({ port: FLEET_CONTROLLER_PORT, timeoutMs: GATEWAY_HEALTH_TIMEOUT_MS, log: logFn });
  const recoveryTargetEndpoints = createSurgeEndpointLister({
    readRuntimeDoc: gatewayId => store.fleetRegistry.get(gatewayId),
    listPods: gatewayId => listSurgePods(spawnKubectl, NAMESPACE, gatewayId),
    readVmReady: probeVmReady,
  });
  const plannedSharedSourceEndpoint = async (gatewayId: string, podUid: string) => {
    const snapshot = await listSurgePods(spawnKubectl, NAMESPACE, gatewayId);
    const [pod] = snapshot.pods;
    if (snapshot.pods.length !== 1 || snapshot.observedPodUids.length !== 1 ||
        pod?.uid !== podUid || !pod.ready || !pod.gatewayContainerRunning || pod.terminating || pod.crashLooping) {
      throw new Error("durable rebuild Shared source no longer owns the sole ready pod");
    }
    return pod;
  };
  const plannedTargetEndpoint = async (gatewayId: string, instanceId: string) => {
    const snapshot = await recoveryTargetEndpoints(gatewayId);
    const [target] = snapshot.pods;
    if (snapshot.pods.length !== 1 || snapshot.observedPodUids.length !== 1 ||
        target?.uid !== gatewayVmPodName(gatewayId, instanceId) || target.terminating || target.crashLooping) {
      throw new Error("durable rebuild target no longer owns the held endpoint");
    }
    return target;
  };
  const rebuildVm = GATEWAY_VM_SPEC ? createGatewayComputeClient(store, logFn) : null;
  const plannedWriters = rebuildVm ? createPlannedRebuildWriters(rebuildVm) : null;
  const rollbackDurableRebuild = rebuildVm ? createDurableRebuildRollbackHandler({
    store, vm: rebuildVm, now: Date.now,
    buildClient: (ip, authority) => createMigrationClientUser(store, privateKey, logFn,
      (gatewayId, slug) => fleetOps.prepareMigrationAgentStores(gatewayId, slug, authority))(() => fleetPodUrl(ip)),
  }) : null;
  const automaticSharedPod = async (gatewayId: string, pod: { uid: string; name: string }) => {
    const resolved = await plannedSharedSourceEndpoint(gatewayId, pod.uid);
    if (resolved.name !== pod.name) throw new Error("automatic Shared rebuild pod identity changed");
    return resolved;
  };
  const migrateUser = createMigrateUserHandler({
    automaticSharedRuntime: {
      verifySharedStores: (proof, commit) => verifySharedStoreCustody(agentStoreAdminCells(), proof, commit),
      store, withRuntimeLock: runGatewayRuntimeExclusive,
      ...(gatewayGitKeys?.initializeSharedSystemConfig ? { initializeSharedSystemConfig: (uid, input) =>
        gatewayGitKeys.initializeSharedSystemConfig!(uid, input) } : {}),
      assertSourceCapability: input => assertSharedDurableSourceCapability({ ...input, privateKey }),
      assertTargetEligibility: input => assertSharedFreshRuntimeEligibility({ ...input, privateKey }),
      podUrl: (gatewayId, pod) => automaticSharedPod(gatewayId, pod).then(current => fleetPodUrl(current.podIP)),
      sourceRecoveryUrl: async (gatewayId, pod, slug) => {
        const endpoint = await automaticSharedPod(gatewayId, pod);
        const health = await recoveryTargetTransport.readPodHealth(endpoint, gatewayId);
        if (!health || health.status !== "ready" || !health.mountedCustomers.includes(slug) || health.migratingIn?.includes(slug)) {
          throw new Error("automatic Shared rebuild cannot recover its original mounted source");
        }
        return fleetPodUrl(endpoint.podIP);
      },
      preflight: ({ gatewayUrl, gatewayId, fromGatewayId, migrationId, uid, slug, claimStartedAt, targetPodUid, targetRelease, expectedSystemConfigCommit }) =>
        requestDurableRebuildPreflight({ gatewayUrl, privateKey, gatewayId, migrationId, uid, slug, expectedSystemConfigCommit,
          targetOpenClawSourceSha: targetRelease.openclawSourceSha, plannedShared: { fromGatewayId, claimStartedAt, targetPodUid, targetRelease } }),
      exclude: ({ gatewayId, slug, migrationId, pod, agentIds }) => runGatewayRuntimeExclusive(async () => {
        const before = await automaticSharedPod(gatewayId, pod);
        await callUnmountRpc(store, { privateKey, gatewayId, gatewayUrl: fleetPodUrl(before.podIP), slug, migrationId, log: logFn,
          agentStoreErasure: { podUid: pod.uid, agentIds, durableSource: true } });
        const after = await automaticSharedPod(gatewayId, pod);
        const health = await recoveryTargetTransport.readPodHealth(after, gatewayId);
        if (before.podIP !== after.podIP || !health || health.status !== "ready" ||
            health.mountedCustomers.includes(slug) || health.migratingIn?.includes(slug)) {
          throw new Error("automatic Shared rebuild source still reports the tenant mounted");
        }
      }),
    },
    ...(plannedWriters ? { plannedRebuild: {
      sourceClient: async (input, writer) => {
        const gatewayId = input.fromGatewayId;
        const url = "podUid" in writer
          ? await plannedSharedSourceEndpoint(gatewayId, writer.podUid).then(pod => fleetPodUrl(pod.podIP))
          : await resolveGatewayFleetUrl(store, gatewayId);
        return createMigrationClientUser(store, privateKey, logFn, fleetOps.prepareMigrationAgentStores)(() => url);
      },
      readProgress: (input, allowCancelled) => readDurableRebuildProgress(store, input, allowCancelled),
      setSourceAdmission: (input, source, state) => setDurableRebuildSourceAdmission(store, input, source, state, Date.now()),
      verifyFreshCandidate: async (input, writers) => {
        const disks = await plannedWriters.verifyFreshCandidate(input, writers);
        const target = await plannedTargetEndpoint(input.toGatewayId, writers.target.instanceId);
        const progress = await readDurableRebuildProgress(store, input);
        if (progress.saved || !isDeepStrictEqual(progress.writers, writers)) {
          throw new Error("durable rebuild placement changed before target reservation");
        }
        await recoveryTargetTransport.holdTargetOpenClaw!({
          gatewayId: input.toGatewayId, slug: input.slug, operationId: `mig-${input.operationId}`,
          targetPod: target, reserveTarget: true,
        });
        return disks;
      },
      releaseFailedCandidate: async input => {
        const progress = await readDurableRebuildProgress(store, input, true);
        if (progress.saved) throw new Error("durable rebuild target reservation cannot be released after source save");
        const target = await plannedTargetEndpoint(input.toGatewayId, progress.writers.target.instanceId);
        await recoveryTargetTransport.unreserveTargetOpenClaw!({
          gatewayId: input.toGatewayId, slug: input.slug, operationId: `mig-${input.operationId}`, targetPod: target,
        });
      },
      save: (input, checkpoint) => saveDurableRebuild(store, input, checkpoint, Date.now()),
      excludeAndReserve: (input, source) => runGatewayRuntimeExclusive(async () => {
        const progress = await readDurableRebuildProgress(store, input);
        if (!progress.saved || !progress.disks || !isDeepStrictEqual(progress.writers.source, source)) {
          throw new Error("durable rebuild has no saved source to exclude");
        }
        await plannedWriters.verifyTargetDisks(input, progress.writers.target, progress.disks);
        if (progress.reserved) {
          if ("podUid" in source) {
            if (!progress.exclusion) throw new Error("durable rebuild Shared source has no journaled exclusion");
            return reserveDurableRebuild(store, input, progress.exclusion, Date.now());
          }
          return reserveDurableRebuild(store, input, source, Date.now());
        }
        if ("podUid" in source) {
          const pod = await plannedSharedSourceEndpoint(input.fromGatewayId, source.podUid);
          const agentIds = await readSharedRebuildAgentIds(store, input.uid, input.slug);
          await callUnmountRpc(store, {
            privateKey, gatewayId: input.fromGatewayId, slug: input.slug, log: logFn,
            migrationId: `mig-${input.operationId}`, agentStoreErasure: { podUid: source.podUid, agentIds },
          });
          const confirmed = await plannedSharedSourceEndpoint(input.fromGatewayId, source.podUid);
          const health = await recoveryTargetTransport.readPodHealth(confirmed, input.fromGatewayId);
          if (pod.podIP !== confirmed.podIP || !health || health.status !== "ready" ||
              health.mountedCustomers.includes(input.slug) || health.migratingIn?.includes(input.slug)) {
            throw new Error("durable rebuild Shared source still reports the tenant mounted");
          }
          await plannedWriters.verifyTargetDisks(input, progress.writers.target, progress.disks);
          return reserveDurableRebuild(store, input, { podUid: source.podUid, excludedAgentIds: agentIds }, Date.now());
        }
        await plannedWriters.excludeSource(input, source);
        await plannedWriters.verifyTargetDisks(input, progress.writers.target, progress.disks);
        return reserveDurableRebuild(store, input, source, Date.now());
      }),
      verifyFreshStoreReceipt: async input => {
        const operation = await store.journal.operations.get(input.operationId);
        const intent = operation?.restoreAttempt;
        const receipt = intent?.freshRuntimeStoreReceipt as { boundAt?: unknown; anchors?: unknown } | undefined;
        if (operation?.startedAt !== input.claimStartedAt || operation?.status !== "running" ||
            intent?.gatewayId !== input.toGatewayId || intent.freshRuntimeStores !== true ||
            !Number.isSafeInteger(receipt?.boundAt) || !Array.isArray(receipt?.anchors) || !receipt.anchors.length) {
          throw new Error("durable rebuild target has not proven fresh runtime stores");
        }
      },
      recordTargetProgress: (input, phase) => recordDurableRebuildTargetProgress(store, input, phase, Date.now()),
    } } : {}),
    reconcileHeldNativeReturn: fleetOps.reconcileHeldNativeReturn,
    reconcileHeldNativeOfflineReturn: fleetOps.reconcileHeldNativeOfflineReturn,
    recoverCompensatingNativeReturn: fleetOps.recoverCompensatingNativeReturn,
    prepareIsolatedRecoveryTarget: input => prepareIsolatedRecoveryTarget({
      assertAuthority: recovery => assertWorkspaceMigrationRecoveryAuthority(stateDeps, recovery),
      targetAssigned: async gatewayId => {
        const [unassigned, userRecords] = await Promise.all([
          store.gateways.assignments.isEmpty(gatewayId),
          store.users.records.listByGateway(gatewayId, { limit: 1 }),
        ]);
        return !unassigned || userRecords.length > 0;
      },
      listPods: recoveryTargetEndpoints,
      holdTargetOpenClaw: recoveryTargetTransport.holdTargetOpenClaw!,
      unreserveTargetOpenClaw: recoveryTargetTransport.unreserveTargetOpenClaw!,
    }, input),
    assertMigrationRecoveryAuthority: (input) => assertWorkspaceMigrationRecoveryAuthority(stateDeps, input),
    assertMigrationSourcePreparationAuthority: (input) => assertWorkspaceMigrationSourcePreparationAuthority(stateDeps, input),
    completeMigrationRecovery: (input) => completeWorkspaceMigrationRecovery(stateDeps, input),
    clearMigrationPreparation: (input) => clearWorkspaceMigrationPreparation(stateDeps, input),
    setMigrationPhase: (input) => setWorkspaceMigrationPhase(stateDeps, input),
    reportMigrationProgress: async (gatewayId, event) => {
      const url = await resolveGatewayFleetUrl(store, gatewayId);
      await reportMigrationProgress({ privateKey, resolveGatewayUrl: () => url }, gatewayId, event);
    },
    recordMigrationProgress: ({ operation, event }) =>
      journalOperationProgress(progressJournalDeps(store, logFn), operation, event),
    recoverNativeReturnSource: fleetOps.nativeReturnRecovery.recover,
    recoverAbandonedNativeScheduler: buildAbandonedNativeSchedulerRecovery(store, kubeOps, logFn),
    prepareNativeVmReturn: (input) => prepareNativeVmReturn({
      store, vm: createGatewayComputeClient(store, logFn),
      now: Date.now, wait: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    }, input),
    retireNativeSchedulerBeforeStage: (input, scheduler) => retireNativeSchedulerBeforeStage({
      store, vm: createGatewayComputeClient(store, logFn), log: logFn,
    }, input, scheduler),
    readOperation: (operationId) => store.journal.operations.get(operationId),
    readUserAgentIds: async (uid) => {
      const userRecord = await store.users.records.get(uid);
      if (!userRecord) return [];
      return [...new Set([...(userRecord.openclaw.agentId ? [userRecord.openclaw.agentId] : []), ...userRecord.agents.agentIds])];
    },
    readUser: async (uid) => {
      const userRecord = await store.users.records.get(uid);
      const slug = userRecord?.slug;
      const currentGatewayId = userRecord?.gateway?.gatewayId;
      if (!slug || !currentGatewayId) return null;
      return {
        slug,
        currentGatewayId,
        ...(userRecord.agentStoreShardId != null ? { agentStoreShardId: userRecord.agentStoreShardId } : {}),
      };
    },
    readUserSnapshot: (uid, toGatewayId) => readMigrationUserSnapshot(documents, store, uid, toGatewayId),
    readPrivateProjectAgentWorkspace: async (gatewayId, slug) => readPrivateProjectAgentWorkspace({
      baseUrl: await resolveGatewayFleetUrl(store, gatewayId, { allowUnready: true }),
      gatewayId, privateKey, privateProjectCoachSlug: slug, timeoutMs: GATEWAY_HEALTH_TIMEOUT_MS,
      fetchImpl: fetch, newRequestId: randomUUID,
    }),
    preflightDisklessSharedRecovery: async input => {
      const expected = await readDisklessSharedFreshPreflight(cutoverDeps, input);
      if (!expected) return undefined;
      const gatewayUrl = await resolveGatewayFleetUrl(store, input.toGatewayId);
      if (!gatewayUrl) throw new Error("Diskless Shared compatibility target disappeared");
      const response = await requestDurableRebuildPreflight({
        gatewayUrl, privateKey, gatewayId: input.toGatewayId, uid: input.uid, slug: input.slug,
        migrationId: input.migrationId, expectedSystemConfigCommit: expected.configRevision,
        targetOpenClawSourceSha: input.targetRelease.openclawSourceSha, disklessShared: {
          fromGatewayId: input.fromGatewayId, targetRelease: input.targetRelease, claimStartedAt: input.claimStartedAt,
        },
      });
      const configOmissions = normalizeDurableConfigOmissions(response.skippedSettings);
      if (!configOmissions) throw new Error("Diskless Shared target returned invalid config omissions");
      return { ...expected, configOmissions };
    },
    commitDisklessSharedRecovery: input => commitDisklessSharedRecovery(cutoverDeps, input),
    readExcludedDisklessActivation: input => readDisklessActivationWriterExcluded(store, input),
    readDisklessRestoreAuthority: scope => readUserRestoreAuthoritySnapshot({ store }, scope),
    readScheduleTransfer: (uid, migrationId) => store.users.scheduleTransfers.get(uid, migrationId),
    saveScheduleTransfer: (uid, doc) => store.users.scheduleTransfers.put(uid, doc),
    recordScheduleRestore: (uid, migrationId, restore) => store.users.scheduleTransfers.patch(uid, migrationId, restore),
    ...(centralOpenClawRuntimeComparison ? {
      compareInstalledOpenClaw: centralOpenClawRuntimeComparison,
      comparePairedSharedRuntime: createPairedSharedRuntimeComparison({ store, runKubectl: spawnKubectl, namespace: NAMESPACE, log: logFn }),
      readSharedOpenClawLaunch: (pod: { name: string; uid: string }) => readSharedOpenClawLaunch(spawnKubectl, NAMESPACE, pod),
    } : {}),
    readOpenClawBuild: (gatewayId, release, allowHeldTarget, rebuildTarget) => {
      const listClusterPods = (id: string) => listSurgePods(spawnKubectl, NAMESPACE, id);
      if (rebuildTarget?.phase !== "resuming") {
        return readVerifiedGatewayOpenClawBuild(store, gatewayId, release, { listClusterPods, allowHeldTarget, rebuildTarget });
      }
      return store.transaction({ label: "planned-rebuild.prove-private-resume-build", readOnly: true }, async tx => {
        const now = Date.now();
        const boundFreshStores = await hasBoundFreshBuilderRestoreStores(tx, { ...rebuildTarget, now });
        return readVerifiedGatewayOpenClawBuild(tx, gatewayId, release, {
          listClusterPods, now, rebuildTarget: { ...rebuildTarget, boundFreshStores },
        });
      });
    },
    commitCutover: async (commit) => {
      await commitCutoverAtomic(
        cutoverDeps,
        {
          uid: commit.uid,
          slug: commit.slug,
          toGatewayId: commit.toGatewayId,
          fromGatewayId: commit.fromGatewayId,
          flipMirror: commit.flipMirror,
          ...(commit.builderHandoff ? { builderHandoff: commit.builderHandoff } : {}),
          assignment: {
            source: MIGRATE_USER_KIND,
            updatedByOperationId: null,
          },
          automatic: commit.automatic,
        },
      );
    },
    resolveGatewayUrl: (gatewayId, options) => resolveGatewayFleetUrl(store, gatewayId, options),
    observeSourceTransfer: async (op) => {
      const fresh = await store.journal.operations.get(op.id);
      if (!fresh?.userMigrationV2) return undefined;
      const context={op,state:fresh.userMigrationV2};
      const observed=await retainedSourceRunner(store,context).observe();
      if (observed?.status==='failed' && observed.targetCleanup==='pending') await cleanupRetainedSource(store,privateKey,context);
      return retainedSourceRunner(store,context).observe();
    },
    cleanupSourceTransfer: (op,state)=>cleanupRetainedSource(store,privateKey,{op,state}),
    buildClient: createMigrationClientUser(
      store,
      privateKey,
      logFn,
      fleetOps.prepareMigrationAgentStores,
    ),
    prepareMigrationAgentStores: fleetOps.prepareMigrationAgentStores,
    resolveSourcePlacement: async (uid, currentGatewayId) => {
      const source = await resolveSourceRevision(store, uid, currentGatewayId);
      if (!source) return null;
      return {
        release: source.release,
        ...(source.gatewayClass ? { gatewayClass: source.gatewayClass } : {}),
        ...(source.epoch !== undefined ? { epoch: source.epoch } : {}),
        assignmentMode: source.assignmentMode,
        ...(source.rootUpdatedAt !== undefined ? { rootUpdatedAt: source.rootUpdatedAt } : {}),
        ...(source.agentStoreShardId != null ? { agentStoreShardId: source.agentStoreShardId } : {}),
      };
    },
    resolveTargetPlacement: async (toGatewayId) => {
      const placement = await resolveGatewayPlacement(store, toGatewayId);
      if (!placement) return null;
      return placement.ok
        ? {
            ok: true,
            release: placement.release,
            gatewayClass: placement.gatewayClass,
            ...(placement.agentStoreShardId != null ? { agentStoreShardId: placement.agentStoreShardId } : {}),
          }
        : { ok: false, reason: placement.reason, ...(placement.blocker ? { blocker: placement.blocker } : {}) };
    },
    // The roster quiesce gate: written "quiescing" before the source quiesce
    // RPC, restored "serving" on a pre-cutover rollback (fleet-migration-runner).
    setAssignmentState: async (input) => {
      await markAssignmentState(stateDeps, input);
    },
    readGatewayRootFence: async (gatewayId) => userMigrationV2GatewayRootFence(await readDesiredRoot(store, gatewayId), gatewayId),
    commitV2Cutover: async (input) => {
      await commitCutoverAtomic(
        cutoverDeps,
        {
          uid: input.uid,
          slug: input.slug,
          toGatewayId: input.targetGatewayId,
          fromGatewayId: input.sourceGatewayId,
          flipMirror: input.sourceGatewayId !== input.targetGatewayId,
          assignment: {
            source: MIGRATE_USER_KIND,
            updatedByOperationId: input.operationId,
          },
          userMigrationV2Fence: {
            ...(input.claimStartedAt !== undefined ? {claimStartedAt:input.claimStartedAt} : {}),
            operationId: input.operationId,
            migrationId: input.migrationId,
            uid: input.uid,
            slug: input.slug,
            sourceGatewayId: input.sourceGatewayId,
            sourceEpoch: input.sourceEpoch,
            sourceRelease: input.sourceRelease,
            sourceAssignmentMode: input.sourceAssignmentMode,
            sourceRootFence: input.sourceRootFence,
            targetGatewayId: input.targetGatewayId,
            targetRelease: input.targetRelease,
            targetRootFence: input.targetRootFence,
          },
          automatic: input.automatic,
        },
      );
    },
    useDurableMigration: async (fromGatewayId, toGatewayId, retainedNativeRelease) => {
      const [sourceAuthorization, targetAuthorization] = await Promise.all([
        readGatewayAuthorizationInStore(store, fromGatewayId),
        readGatewayAuthorizationInStore(store, toGatewayId),
      ]);
      if (!sourceAuthorization) {
        throw new Error(`source gateway ${fromGatewayId} has no durable root`);
      }
      if (!targetAuthorization) {
        throw new Error(`target gateway ${toGatewayId} has no durable root`);
      }
      const sourceData = sourceAuthorization.gateway as DurableGateway;
      const targetData = targetAuthorization.gateway as DurableGateway;
      if (!migrationSourceReady(sourceData, retainedNativeRelease)) {
        throw new Error(
          `source gateway ${fromGatewayId} is not migration-ready ` +
          `(desiredStatus=${sourceData.desiredStatus}, desiredRelease=${sourceData.desiredRelease}, ` +
          `liveRelease=${sourceData.liveRelease}); requires running or draining with a converged release`,
        );
      }
      if (!migrationTargetRootIsStable(targetData)) {
        throw new Error(
          `target gateway ${toGatewayId} is not migration-ready ` +
          `(desiredStatus=${targetData.desiredStatus}, desiredRelease=${targetData.desiredRelease}, ` +
          `liveRelease=${targetData.liveRelease}); requires running with a converged release`,
        );
      }
      const gatewayClass = (data: typeof sourceData) => resolveGatewayClass({
        gatewayClass: data.gatewayClass ?? undefined,
        profile: data.profile ?? undefined,
        imageProfile: data.imageProfile ?? undefined,
      });
      return gatewayClass(sourceData) !== "shared" && gatewayClass(targetData) !== "shared";
    },
    findPreemptedVm: async (gatewayId, sinceMs) => {
      const runtime = vmGatewayRuntimeRef.current;
      const instanceName = runtime ? await runtime.detectPreemption(gatewayId, sinceMs) : null;
      if (runtime && instanceName) {
        await runGatewayRuntimeExclusive(() => runtime.recoverUnreachable(gatewayId)).catch((error: unknown) => {
          logFn(`[migrate-customer] ⚠ ${gatewayId}: restart of preempted VM ${instanceName} deferred to the heartbeat recovery: ${error instanceof Error ? error.message : String(error)}`);
        });
      }
      return instanceName;
    },
    genMigrationId: migrationIdForOperation,
    now: () => Date.now(),
    sleep: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    log: logFn,
  });

  const revokeAgentStore = createAgentStoreCredentialRevoker(agentStoreAdminCells());
  const retireGateway = createRetireGatewayHandler({
    revokeAgentStoreCredentials: async (gatewayId, assertCurrent) => {
      const agentStoreShardId = await resolveStoredGatewayAgentStoreShardId(store, gatewayId);
      return revokeAgentStore(gatewayId, assertCurrent, { agentStoreShardId });
    },
    isPausedIsolatedSourceFencedOff: (input) => pausedIsolatedRetirementSourceFencedOff({
      store,
      describe: (name, zone) => createGatewayComputeClient(store, logFn).describe(name, zone),
      podsAbsent: async (gatewayId) =>
        (await kubeOps.readGatewayPodDiagnostics({ namespace: NAMESPACE, gatewayId })).status === "missing",
    }, input),
    verifyRetirementClaim: ({ gatewayId, operationId, version }) =>
      verifyGatewayRetirementClaimAtomic({
        store,
        gatewayId,
        operationId,
        version,
        now: Date.now(),
        updatedBy: "cowboy-retire-gateway",
      }),
    readMountedUsers: async (gatewayId) => {
      const runtime = await store.fleetRegistry.get(gatewayId);
      return runtime === null ? [] : readMountedUsers(runtime as unknown as Record<string, unknown>);
    },
    helmUninstallGateway: gatewayRetirementUninstaller(
      store, gatewayId => helm.removeInstance({ namespace: NAMESPACE, gatewayId }), fleetOps.retirementUninstallPolicy,
    ),
    readAssignmentsForGateway: async (gatewayId) => {
      const assignments = await store.gateways.assignments.list(gatewayId);
      return assignments.map((a) => ({ uid: a.uid, slug: a.slug }));
    },
    deleteGlmGateway: (gatewayId, claim) => finishRebuildAwareRetirement(store, gatewayId, claim, Date.now()),
    deleteGatewayPersistentVolumeClaim: createGatewayPersistentVolumeClaimDeleter(kubeOps),
    deleteGatewayKubeSecret: async (gatewayId) =>
      kubeOps.deleteSecret({ namespace: NAMESPACE, name: `gateway-auth-token-${gatewayId}` }),
    deleteAuthTokenSecret: async (gatewayId) => {
      await deleteSecret(`gateway-auth-token-${gatewayId}`);
    },
    deleteGatewayServiceAccount: async (gatewayId) =>
      kubeOps.deleteServiceAccount({
        namespace: NAMESPACE,
        name: isolatedGatewayServiceAccountName(gatewayId),
      }),
    deleteGatewayModelKeyKubeSecret: async (gatewayId) =>
      kubeOps.deleteSecret({ namespace: NAMESPACE, name: gatewayModelKeySecretName(gatewayId) }),
    deleteGatewayModelKeySource: async (gatewayId) => {
      await modelKeySourceIssuer.syncGatewayModelKeySource({
        gatewayId,
        gatewayClass: "isolated",
        desiredStatus: "retired",
      });
    },
    teardownGatewayServiceAccount: gatewaysHaveGoogleServiceAccounts(process.env.GKE_WORKLOAD_IDENTITY_PROJECT)
      ? createGatewayServiceAccountTeardown({
        projectId: requireEnv(
          "GOOGLE_CLOUD_PROJECT",
          "gateway service-account teardown must target this env's GCP project",
        ),
        log: logFn,
        request: async ({ url, method }) => {
          const auth = new GoogleAuth({
            scopes: ["https://www.googleapis.com/auth/cloud-platform"],
          });
          const client = await auth.getClient();
          const res = await client.request<unknown>({ url, method });
          return { status: res.status };
        },
      })
      : undefined,
    syncFleetIngress: fleetOps.syncFleetIngress,
    pollIntervalMs: 5_000,
    now: () => Date.now(),
    wait: (ms) => new Promise((r) => setTimeout(r, ms)),
    log: logFn,
  });

  const rollbackTransport = createSurgePodTransport({ privateKey, log: logFn });
  const rollbackUnadmittedActivationTarget = createUserActivationRollRecoveryOwner({
    store, namespace: NAMESPACE, helm, chartFingerprint: fleetOps.chartFingerprint,
    runExclusive: fleetOps.runRuntimeRecovery,
    readRelease: (gatewayId, release) => readGatewayArtifactInStore(store, gatewayId, release),
    prepareIntent: async (gateway, artifact) => {
      const intent = await prepareDesiredGatewayIntent({ passDeps: fleetOps, gateway, artifact, instance: undefined });
      if (!intent) throw new Error('User rollback immutable live intent is unavailable');
      return intent.opts;
    },
    listPods: gatewayId => listSurgePods(spawnKubectl, NAMESPACE, gatewayId),
    readPodHealth: rollbackTransport.readPodHealth,
    holdTarget: rollbackTransport.holdTargetOpenClaw!, unreserveTarget: rollbackTransport.unreserveTargetOpenClaw!,
    readTemplateObjects: async gatewayId => {
      const result = await spawnKubectl(['-n', NAMESPACE, 'get', 'deployment,replicaset,pod', '-l', `app=octogee-gateway,gateway-instance=${gatewayId}`, '-o', 'json']);
      if (result.code !== 0) throw new Error(`User rollback template inspection failed: ${result.stderr.trim()}`);
      return JSON.parse(result.stdout) as unknown;
    },
    now: Date.now, wait: () => new Promise(resolve => setTimeout(resolve, 1000)), log: logFn,
  });
  const rollout = createRolloutHandler({
    requiresInitialGatewayRelease: fleetOps.requiresInitialGatewayRelease,
    rollbackUnadmittedActivationTarget,
    readGatewayDoc: (gatewayId) => readDesiredRoot(store, gatewayId),
    readReleasePayload: (gatewayId, release) => readGatewayArtifactInStore(store, gatewayId, release),
    readDeploymentPrerequisiteError: async (gatewayId) => {
      if (!(await isVmGateway(store, gatewayId))) return null;
      const vmRuntime = vmGatewayRuntimeRef.current;
      if (!vmRuntime) return `gateway ${gatewayId}: gce-vm deployment requires configured VM runtime`;
      return vmRuntime.readDeploymentPrerequisiteError(gatewayId);
    },
    activateDesiredRelease: input => activateGatewayDesiredRelease(
      store, input, Date.now, {
        requiresInitialGatewayRelease: fleetOps.requiresInitialGatewayRelease,
        activationGuard: fleetOps.checkGatewayRolloutActivation,
        readBuild: (tx, id, release) => readVerifiedGatewayOpenClawBuild(tx, id, release, {
          listClusterPods: gatewayId => listSurgePods(spawnKubectl, NAMESPACE, gatewayId),
        }),
      },
    ),
    requestReconcileTick: (gatewayId) => requestReconcileTickRef.fire?.(gatewayId),
    releaseRecordTimeoutMs: 60_000,
    convergeTimeoutMs: 45 * 60_000,
    pollIntervalMs: 5_000,
    now: () => Date.now(),
    wait: (ms) => new Promise((r) => setTimeout(r, ms)),
    log: logFn,
  });

  const { deprovisionUser, suspendUser, eraseUser } = buildUserRemovalHandlers({
    documents, store, logFn, kubeOps, privateKey, deleteHostingSites, userLifecycle, accounts, provisioning, gatewayGitKeys,
  });

  const restartGateway = createRestartGatewayHandler({
    recoverRestore: (op, ctx) => fleetOps.runRuntimeRecovery(() => recoverSharedRestoreRuntime({ store, namespace: NAMESPACE, sourceSha: process.env.BUILD_SHA ?? '', runKubectl: spawnKubectl }, op, ctx)),
    recoverSource: (op, ctx) => fleetOps.runRuntimeRecovery(() => recoverSharedSourceRuntime({
      store, namespace: NAMESPACE, sourceSha: process.env.BUILD_SHA ?? '', runKubectl: spawnKubectl,
      releaseAuthority: CENTRAL_RELEASE_ROUTE_DEPS.releaseAuthority,
    }, op, ctx)),
    kubeOps: {...kubeOps,restartOpenClawInPlace: async ({name}) => {
      const gatewayId=name.slice('octogee-gateway-'.length);
      if(name!==deploymentNameForInstance(gatewayId))throw new Error('gateway restart deployment identity mismatch');
      await restartGatewayProcess({store,namespace:NAMESPACE,runKubectl:spawnKubectl},gatewayId);
    }},
    namespace: NAMESPACE,
    resolveLiveRevisionId: async (gatewayId) => (await isServingRuntime(store, gatewayId)) ? gatewayId : null,
    now: () => Date.now(),
    log: logFn,
  });

  const recycleGateway = createRecycleGatewayHandler({
    readDesiredStatus: async (gatewayId) => (await readDesiredRoot(store, gatewayId))?.desiredStatus ?? null,
    setDesiredStatus: async (gatewayId, status) => {
      await withGatewayRuntimeMutation(store,gatewayId,async transaction => {
        await transaction.gateways.roots.patch(gatewayId,
          { desiredStatus: status, updatedAt: Date.now(), updatedBy: "cowboy-recycle-gateway" });
      });
    },
    readServingRevisionId: async (gatewayId) => (await isServingRuntime(store, gatewayId)) ? gatewayId : null,
    readAvailableReplicas: (revisionId) =>
      kubeOps.readAvailableReplicas({
        namespace: NAMESPACE,
        name: deploymentNameForInstance(revisionId),
      }),
    now: () => Date.now(),
    wait: (ms) => new Promise((r) => setTimeout(r, ms)),
    log: logFn,
    drainTimeoutMs: 180_000,
    readyTimeoutMs: 420_000,
    pollIntervalMs: 5_000,
  });

  const gatewayVm = createGatewayVmHandler({
    assertRuntimeMutation: (gatewayId) => withGatewayRuntimeMutation(store, gatewayId, async () => undefined),
    replaceStoppedVm: async (gatewayId, operationId, assertAuthority, options) => {
      const runtime = vmGatewayRuntimeRef.current;
      if (!runtime) throw new Error("retained-home boot replacement requires configured GCE runtime");
      const assertCurrent = async () => {
        await assertAuthority();
        await withGatewayRuntimeMutation(store, gatewayId, async () => undefined, options?.forceOwnerUid ? operationId : undefined);
      };
      return runNormalFleetMutation(store, {
        actor: "cowboy", forced: !!options?.forceOwnerUid, what: "replace-builder-platform-boot", why: options?.forceOwnerUid ? "Operator accepted possible boot data loss for retained VM recovery" : "Replace a stopped platform image while retaining the exact user home and pinned recovery images",
        target: { gatewayId, operationId }, preActionStatus: {}, mutation: { retainedHome: true, ...(options?.forceOwnerUid ? { forceOwnerUid: options.forceOwnerUid } : {}) },
        action: () => runtime.replaceStoppedVm(gatewayId, operationId, assertCurrent, options),
      });
    },
    vm: createGatewayComputeClient(store, logFn),
    readGateway: async (gatewayId) => {
      vmGatewayRuntimeRef.current?.assertVmPauseNotPending(gatewayId);
      const runtime = await store.fleetRegistry.get(gatewayId);
      return runtime === null ? null : { runtime: runtime.runtime, vm: runtime.vm ?? null };
    },
    writeVmState: (gatewayId, vm) => store.fleetRegistry.patch(gatewayId, { vm }),
    requestHomeCheckpoint: (gatewayId, requestedAt) => requestHomeCheckpoint(store, gatewayId, requestedAt),
    readHomeCheckpointCompletedAt: (gatewayId) => readHomeCheckpointCompletedAt(store, gatewayId),
    clearHomeCheckpointRequest: (gatewayId) => clearHomeCheckpointRequest(store, gatewayId),
    clearVmForReplacement: async (gatewayId) => {
      await clearReplacedVm({ store, log: logFn }, gatewayId);
    },
    readParkedVm: (ownerUid) => readParkedVm(store, ownerUid),
    clearParkedVm: (ownerUid) => clearParkedVm(store, ownerUid),
    wait: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    now: () => Date.now(),
    log: logFn,
  });

  const archiveGrant = resolveParkedHomeArchiveGrant(ENVIRONMENT_SETTINGS.name, process.env.GATEWAY_TEST_HOME_ARCHIVE_GRANT);
  const releaseHomeBackup = createHomeBackupReleaseHandler({ store, vm: createGatewayComputeClient(store, logFn), archiveGrant });
  const archiveHome = createHomeArchiveHandler({ store, vm: createGatewayComputeClient(store, logFn), grant: archiveGrant });

  return {
    "add-gateway": addGateway,
    "prewarm-gateway": createParkedPrewarmHandler({
      store,
      readVmRuntime: () => vmGatewayRuntimeRef.current ?? null,
      probeReady: async (gatewayId, instanceId) => {
        const runtime = await store.fleetRegistry.get(gatewayId);
        const endpoint = endpointFromVm(gatewayId, runtime?.vm);
        return runtime?.vm?.instanceId === instanceId && endpoint !== null && await probeVmReady(endpoint, gatewayId);
      },
      requestReconcileTick: (gatewayId) => requestReconcileTickRef.fire?.(gatewayId),
      now: Date.now,
      log: logFn,
    }),
    "gateway-vm": (op, ctx) => op.input.action === RELEASE_RESTORED_HOME_BACKUP
      ? releaseHomeBackup(op, ctx)
      : runGatewayRuntimeExclusive(() => op.input.action === "archive" ? archiveHome(op, ctx) : gatewayVm(op, ctx)),
    [MIGRATE_USER_KIND]: (op, ctx) => {
      if (!hasDurableRebuildRollback(op as Operation & Pick<OperationRecord, "sourceRuntimeRecovery">)) return migrateUser(op, ctx);
      if (!rollbackDurableRebuild) throw new Error("durable rebuild rollback virtual machine authority is unavailable");
      return rollbackDurableRebuild(op, ctx);
    },
    "retire-gateway": retireGateway,
    "restart-gateway": restartGateway,
    "recycle-gateway": recycleGateway,
    "scale-shared-member": async () => ({
      steps: [],
      success: false,
      error: "terminal Shared gateway autoscaler journals cannot be executed",
    }),
    rollout,
    "deprovision-user": deprovisionUser,
    "suspend-user": suspendUser,
    "erase-user": eraseUser,
  };
}

function timestampMillis(value: unknown): number | null {
  if (typeof value === "number" && Number.isFinite(value)) return value;
  if (value instanceof Date) return value.getTime();
  if (
    value &&
    typeof value === "object" &&
    typeof (value as { toMillis?: unknown }).toMillis === "function"
  ) {
    const result = (value as { toMillis: () => unknown }).toMillis();
    return typeof result === "number" && Number.isFinite(result) ? result : null;
  }
  return null;
}

function deletionEnvironment(): string {
  return (process.env.GOOGLE_CLOUD_PROJECT ?? "").endsWith("-test")
    ? "test"
    : "prod";
}

function deletionGatewayClass(gateway: Pick<GatewayRoot, "gatewayClass" | "profile" | "imageProfile"> | undefined): string | null {
  if (!gateway) return null;
  const gatewayClass = isGatewayClass(gateway.gatewayClass) ? gateway.gatewayClass : undefined;
  const profile = isGatewayProfile(gateway.profile) ? gateway.profile : undefined;
  const imageProfile = isGatewayProfile(gateway.imageProfile) ? gateway.imageProfile : undefined;
  return resolveGatewayClass({ gatewayClass, profile, imageProfile });
}

async function deletionGateway(
  store: PlatformStateStore,
  currentGatewayId: string | null | undefined,
): Promise<GatewayRoot | undefined> {
  if (typeof currentGatewayId !== "string") return undefined;
  return (await store.gateways.roots.get(currentGatewayId)) ?? undefined;
}

export async function ensureAnonymousDeletionArchive(
  documents: Pick<UserDocuments, "account">,
  store: PlatformStateStore,
  deletionId: string,
  product: Pick<ProductUserLifecycle, "archive"> | null,
): Promise<string> {
  const job = await store.jobs.deletions.get(deletionId);
  if (job === null) throw new Error(`deletion job missing: ${deletionId}`);
  if (job.archiveId) return job.archiveId;
  if (job.uid === undefined) throw new Error(`deletion job ${deletionId} has no uid`);
  const uid = job.uid;
  const [account, gateway] = await Promise.all([
    documents.account(uid),
    deletionGateway(store, job.currentGatewayId),
  ]);
  const productArchive = product === null ? { fields: {}, usageRollup: {} } : await product.archive(uid, account);
  const { archivedAt, ...record } = buildAnonymousOperationalArchive({
    archivedAt: Date.now(),
    createdAt: timestampMillis(account?.createdAt),
    deletionRequestedAt: job.requestedAt,
    environment: deletionEnvironment(),
    productFields: productArchive.fields,
    gatewayClass: deletionGatewayClass(gateway),
    rollup: productArchive.usageRollup,
  });
  return store.transaction({ label: "erase-customer.archive" }, async (tx) => {
    const current = await tx.jobs.deletions.get(deletionId);
    if (current === null) throw new Error(`deletion job missing: ${deletionId}`);
    if (current.archiveId) return current.archiveId;
    const archiveId = await tx.jobs.archives.create({ archivedAt, record });
    await tx.jobs.deletions.patch(deletionId, { archiveId, updatedAt: Date.now() });
    return archiveId;
  });
}

const PROJECT_AGENT_SECRET_PATH = /^users\/([^/]+)\/secrets\/([^/]+)$/u;

export async function deleteProjectAgentCredentialSecrets(store: PlatformStateStore, docPaths: readonly string[]): Promise<void> {
  const secrets = docPaths.map((docPath) => {
    const match = PROJECT_AGENT_SECRET_PATH.exec(docPath);
    if (match === null) throw new Error(`project-agent credential is not a user secret: ${docPath}`);
    return { uid: match[1], secretId: match[2] };
  });
  await store.transaction({ label: "suspend-customer.delete-project-agent-secrets" }, async (tx) => {
    for (const { uid, secretId } of secrets) await tx.secrets.delete(uid, secretId);
  });
}

async function retainProductVerificationContext(
  store: PlatformStateStore,
  deletionId: string,
  archiveId: string,
  verificationContext: (productContext: ProductContext) => ProductContext | null,
): Promise<void> {
  await store.transaction({ label: "erase-customer.retain-posthog-mapping" }, async (tx) => {
    const job = await tx.jobs.deletions.get(deletionId);
    if (job === null) throw new Error(`deletion job missing: ${deletionId}`);
    if (job.suspensionOperationId) {
      const suspension = await tx.journal.operations.get(job.suspensionOperationId);
      if (suspension) {
        if (suspension.kind !== "suspend-user" || suspension.status !== "succeeded" ||
            suspension.input.uid !== job.uid || suspension.input.deletionId !== deletionId) {
          throw new Error(`deletion job ${deletionId} has mismatched suspension proof`);
        }
        await tx.journal.operations.delete(suspension.id);
      }
    }
    await tx.jobs.deletions.patch(
      deletionId,
      productVerificationJobPatch(verificationContext(job.productContext ?? {}), archiveId, Date.now()),
    );
  });
}

export function buildUserRemovalHandlers(removal: UserRemovalOptions) {
  return {
    deprovisionUser: buildDeprovisionUserHandler(removal),
    suspendUser: buildSuspendUserHandler(removal),
    eraseUser: buildEraseUserHandler(removal),
  };
}

export interface UserRemovalOptions {
  documents: UserDocuments;
  store: PlatformStateStore;
  logFn: (message: string) => void;
  kubeOps: Pick<KubeOps, "readAvailableReplicas" | "readGatewayPodDiagnostics">;
  privateKey: string;
  deleteHostingSites?: HostingCleanup;
  userLifecycle: ProductUserLifecycle | null;
  accounts: UserAccountReader;
  provisioning: ErasureProvisioning | null;
  gatewayGitKeys: ControllerProvisioningGit | null;
}

function userDataScope(cleanup: UserCleanupContext, currentOperationId: string, suspensionOperationId?: string): UserDataScope {
  return {
    uid: cleanup.uid,
    slug: cleanup.slug,
    email: cleanup.email,
    chatArtifactIds: cleanup.chatArtifactIds,
    agentImportIds: cleanup.agentImportIds,
    currentOperationId,
    ...(suspensionOperationId ? { suspensionOperationId } : {}),
  };
}

function buildEraseUserHandler({ documents, store, logFn, kubeOps, privateKey, deleteHostingSites, userLifecycle, provisioning, gatewayGitKeys }: UserRemovalOptions) {
  const cloudCleanup = buildUserCloudCleanupDeps(store, logFn, deleteHostingSites, userLifecycle, provisioning);
  const deleteVm = cloudCleanup.deleteVm;
  const clusterAbsent = async (gatewayId: string) => {
    if (!await retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, gatewayId, deploymentNameForInstance(gatewayId))) return false;
    const pvc = await spawnKubectl(["-n", NAMESPACE, "get", `pvc/octogee-gateway-${gatewayId}-data`, "--ignore-not-found=true", "-o", "name"]);
    if (pvc.code !== 0) throw new Error("User PostgreSQL erasure could not inspect retained gateway home storage");
    return !pvc.stdout.trim();
  };
  const resolveCleanupShardId = async (cleanup: UserCleanupContext) =>
    cleanup.agentStoreShardId ?? (await store.users.records.get(cleanup.uid))?.agentStoreShardId ?? undefined;
  const eraseAgentStores = createUserAgentStoreErasure({
    store, now: Date.now,
    eraseStores: async (cleanup, custody) => eraseUserAgentStores(
      agentStoreAdminCells(),
      { ...cleanup, agentStoreShardId: await resolveCleanupShardId(cleanup) },
      custody,
    ),
    sharedGatewayRetired: gatewayId => isRetiredSharedGatewayForDeletion(store, gatewayId, clusterAbsent),
    runtimeAbsent: async (gatewayId, runtime) => runtime === "cluster" ? clusterAbsent(gatewayId) :
      !await createGatewayComputeClient(store, logFn).findByLabels({ "octogee-gateway-id": gatewayId.toLowerCase(), "octogee-environment": VM_ENVIRONMENT }),
    ...(GATEWAY_VM_SPEC
      ? {
          readRetiredNativeVmEvidence: (scope) => readRetiredNativeVmEvidence({
            store, vm: createGatewayComputeClient(store, logFn), environment: VM_ENVIRONMENT,
          }, scope),
          ownerHomeAbsent: async (uid: string) => {
            const instances = await createGatewayComputeClient(store, logFn).list({ labels: { "octogee-owner-uid": uid.toLowerCase(), "octogee-environment": VM_ENVIRONMENT } });
            const homes = await createUserHomeServices(store, logFn).provider.remainingOwnerHomes(uid);
            return instances.length === 0 && homes.length === 0;
          },
        }
      : {}),
    eraseVm: deleteVm === undefined ? undefined : async (uid) => {
      if ((await store.users.records.get(uid))?.home.homeArchive !== undefined) await markCloudTeardown(store, uid);
      await deleteVm(uid);
    },
    readSharedSource: async gatewayId => {
      const gateway = await readDesiredRoot(store, gatewayId) as DurableGateway | null;
      if (!gateway || gateway.gatewayClass !== "shared" || gateway.ownerUid != null ||
          gateway.desiredStatus !== "running" || gateway.desiredRelease !== gateway.liveRelease) return null;
      const diagnostics = await kubeOps.readGatewayPodDiagnostics({ namespace: NAMESPACE, gatewayId });
      if (diagnostics.status !== "ready" || diagnostics.totalPods !== 1 || diagnostics.pods.length !== 1 ||
          diagnostics.pods[0]!.deleting || !diagnostics.pods[0]!.uid) return null;
      const response = await requestFleetState({ baseUrl: await resolveGatewayFleetUrl(store, gatewayId), gatewayId,
        privateKey, timeoutMs: GATEWAY_HEALTH_TIMEOUT_MS, fetchImpl: fetch, newRequestId: randomUUID });
      if (!response.ok) throw new Error(`User PostgreSQL erasure source read refused: ${response.status}`);
      const source = await response.json() as SharedAgentErasureSource;
      if (source.podUid !== diagnostics.pods[0]!.uid) throw new Error("User PostgreSQL erasure source pod changed");
      return source;
    },
    unmountSharedUser: (gatewayId, cleanup, agentStoreErasure, operation) => callUnmountRpc(store, { privateKey,
      gatewayId, slug: cleanup.slug, log: logFn, tag: "erase",
      migrationId: `erase-${operation.id}-claim-${operation.startedAt}`, agentStoreErasure }),
  });
  return createEraseUserHandler({
    loadDeletionJob: async (deletionId) => {
      const job = await store.jobs.deletions.get(deletionId);
      if (job === null) return null;
      if (job.uid === undefined) throw new Error(`deletion job ${deletionId} is malformed`);
      let cleanupContext = (job.cleanupContext as UserCleanupContext | undefined) ?? null;
      if (job.status === "hibernating" && cleanupContext) {
        if (cleanupContext.uid !== job.uid || cleanupContext.slug !== (job.slug ?? "")) {
          throw new Error(`deletion job ${deletionId} has mismatched cleanup scope`);
        }
        const captured = new Set(cleanupContext.chatArtifactIds);
        for (const artifact of await store.chatArtifacts.listForOwner(job.uid)) captured.add(artifact.artifactId);
        if (captured.size !== cleanupContext.chatArtifactIds.length) {
          cleanupContext = { ...cleanupContext, chatArtifactIds: [...captured].sort() };
          await store.jobs.deletions.patch(deletionId, { cleanupContext: cleanupContext as unknown as OpaqueMap },
            { revision: job.revision, status: ["hibernating"] });
        }
      }

      return {
        uid: job.uid,
        status: job.status,
        eraseAfter: job.eraseAfter,
        productContext: job.productContext ?? {},
        archiveId: job.archiveId ?? null,
        cleanupContext,
        suspensionOperationId: job.suspensionOperationId,
      };
    },
    ensureAnonymousArchive: (deletionId) =>
      ensureAnonymousDeletionArchive(documents, store, deletionId, userLifecycle),
    retainProductVerificationContext: (deletionId, archiveId) =>
      retainProductVerificationContext(store, deletionId, archiveId, userLifecycle?.verificationContext ?? (() => null)),
    ensureOwnedGatewayRetired: (cleanup, deletionId) =>
      ensureOwnedGatewaysRetired({
        store,
        uid: cleanup.uid,
        deletionId,
        now: Date.now(),
        preserveRetirementProof: proof => preserveUserGatewayRetirement(store, cleanup.uid, deletionId, proof),
        gitKeys: { client: gatewayGitKeys, log: logFn },
      }),
    findUndrainedArtifactIds: async (artifactIds) => {
      const [stock, product] = await Promise.all([
        Promise.all(artifactIds.map(id => store.chatArtifacts.get(id))),
        userLifecycle?.data.undrainedArtifactIds(artifactIds) ?? [],
      ]);
      const now = new Date().toISOString();
      return [...new Set([...product, ...stock.flatMap(job =>
        job?.status === "processing" && job.lease && job.lease.expiresAt > now ? [job.artifactId] : [])])];
    },
    eraseAgentStores,
    cloudErase: async (cleanup, currentOperationId, suspensionOperationId) => {
      await assertErasureSlugOwnership(store, cleanup);
      await assertNoUserAgentStores(
        agentStoreAdminCells(),
        { ...cleanup, agentStoreShardId: await resolveCleanupShardId(cleanup) },
      );
      return nukeUserCloudSide({ ...cleanup, ...userDataScope(cleanup, currentOperationId, suspensionOperationId) }, cloudCleanup);
    },
    verifyErasure: async (cleanup, currentOperationId, suspensionOperationId) => {
      const scope = userDataScope(cleanup, currentOperationId, suspensionOperationId);
      const remaining = await remainingUserRecords(store, userLifecycle?.data, scope);
      remaining.push(...await cloudCleanup.remainingUserStorage(scope));
      for (const userId of [
        cleanup.mmUserId,
        cleanup.mmCoachUserId,
        ...cleanup.projectAgentMmUserIds,
      ]) {
        if (userId && await cloudCleanup.channels.userExists(userId)) {
          remaining.push(`mattermost/users/${userId}`);
        }
      }
      return remaining;
    },
    finalizeVerifiedErasure: async (deletionId, archiveId) => {
      await store.transaction({ label: "erase-customer.finalize-verified" }, async (tx) => {
        await tx.jobs.archives.merge(archiveId, { cleanupOutcomeCodes: ["verified_erasure"] });
        await tx.jobs.deletions.patch(deletionId, { status: "verified_pending_completion", archiveId, verifiedAt: Date.now() });
      });
    },
    product: userLifecycle?.erasure,
    now: () => Date.now(),
  });
}

function buildSuspendUserHandler({ store, privateKey, logFn, kubeOps, userLifecycle, accounts, gatewayGitKeys }: UserRemovalOptions) {
  const decryptConnectorSecret = createConnectorSecretDecryptor();
  const signIn = buildUserSignInHosts(logFn);
  return createSuspendUserHandler({
    assertRestoreNotInProgress: (uid) => assertUserRestoreNotInProgress(store, uid),
    blockChatSignIn: (mmUserId) => signIn.channels.blockSignIn(mmUserId),
    blockGitSignIn: (workspaceSlug) => signIn.git.blockSignIn(workspaceSlug),
    loadDeletionJob: async (deletionId) => {
      const job = await store.jobs.deletions.get(deletionId);
      if (job === null) return null;
      return {
        uid: job.uid ?? "",
        slug: job.slug ?? null,
        currentGatewayId: job.currentGatewayId ?? null,
        productContext: job.productContext ?? {},
        cleanupContext: (job.cleanupContext as UserCleanupContext | undefined) ?? null,
      };
    },
    loadCleanupContext: (uid) => loadUserCleanupContext({ store, accounts, product: userLifecycle }, uid),
    persistCleanupContext: (deletionId, cleanupContext) =>
      store.jobs.deletions.patch(deletionId, { cleanupContext: cleanupContext as unknown as OpaqueMap, status: "suspending", updatedAt: Date.now() }),
    cancelUserMigrations: (uid, deletionId) =>
      cancelUserMigrationsForSuspension(store, uid, deletionId, Date.now()),
    deactivateUserVisibility: (uid) => deactivateUserVisibility(store, uid),
    unmountFromGateway: createUserDeletionUnmount(store, privateKey, logFn, kubeOps),
    releasePlacement: (uid, gatewayId) => releaseUserPlacement(store, uid, gatewayId),
    revokeConnectorGrants: (uid) =>
      revokeAllConnectorGrantsForUser(uid, CONNECTOR_OAUTH_REVOCATION_TARGETS, {
        secrets: store.secrets,
        decryptSecret: decryptConnectorSecret,
        logger: { warn: logFn },
      }),
    revokeModelBrokerAccess: (uid) =>
      revokeOwnerModelBrokerTokens(store, uid, Date.now()),
    deleteCredentialSecrets: async (secretNames) => {
      for (const secretName of secretNames) await deleteSecret(secretName);
    },
    retireProjectAgentMattermostUsers: async (userIds) => {
      const channels = createMattermostChannelHost({
        baseUrl: requireEnv("MM_URL", "project-agent suspension requires Mattermost"),
        adminToken: requireEnv("MM_ADMIN_TOKEN", "project-agent suspension requires Mattermost"),
        log: logFn,
      });
      await channels.erase({ teamId: null, ownerUserId: null, channelIds: [], userIds });
    },
    deleteProjectAgentCredentialDocs: (docPaths) => deleteProjectAgentCredentialSecrets(store, docPaths),
    ensureOwnedGatewaysRetired: (uid, deletionId) =>
      ensureOwnedGatewaysRetired({
        store,
        uid,
        deletionId,
        now: Date.now(),
        preserveRetirementProof: proof => preserveUserGatewayRetirement(store, uid, deletionId, proof),
        gitKeys: { client: gatewayGitKeys, log: logFn },
      }),
    markSuspended: (deletionId) => markSuspendedAndReleaseErasure(store, deletionId, Date.now()),
    product: userLifecycle?.suspension,
    now: () => Date.now(),
  });
}

function createUserDeletionUnmount(
  store: PlatformStateStore,
  privateKey: string,
  logFn: (msg: string) => void,
  kubeOps: Pick<KubeOps, "readAvailableReplicas" | "readGatewayPodDiagnostics">,
) {
  return createUnmountFromGateway({
    isRetiredSharedGateway: (gatewayId) => isRetiredSharedGatewayForDeletion(store, gatewayId,
      (id) => retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, id, deploymentNameForInstance(id))),
    isGatewayAbsent: async (gatewayId) => {
      const [root, runtime, unassigned, userRecords] = await Promise.all([
        store.gateways.roots.get(gatewayId),
        store.fleetRegistry.get(gatewayId),
        store.gateways.assignments.isEmpty(gatewayId),
        store.users.records.listByGateway(gatewayId, { limit: 1 }),
      ]);
      return root === null && runtime === null && unassigned && userRecords.length === 0 &&
        await retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, gatewayId, deploymentNameForInstance(gatewayId));
    },
    ...(GATEWAY_VM_SPEC ? {
      isInactiveRetiredNativeVmForSuspension: (gatewayId: string, { uid, deletionId }: { uid: string; deletionId: string }) =>
        isInactiveRetiredNativeVmForSuspension({
          store, vm: createGatewayComputeClient(store, logFn), environment: VM_ENVIRONMENT,
        }, uid, deletionId, gatewayId),
    } : {}),
    resolveGatewayUnmountTarget: async (gatewayId) => {
      const authorization = await readGatewayAuthorizationInStore(store, gatewayId);
      if (!authorization) return null;
      const runtime = await store.fleetRegistry.get(gatewayId);
      if (runtime?.lifecycle !== "serving") return null;
      return {
        gatewayId,
        revisionId: gatewayId,
        profile: authorization.config.profile ?? "standard",
        runtime: resolveGatewayRuntime(runtime.runtime),
      };
    },
    isRuntimeAbsent: (gatewayId, revisionId) =>
      retiredSharedGatewayRuntimeAbsent(kubeOps, NAMESPACE, gatewayId, deploymentNameForInstance(revisionId)),
    unmountRpc: ({ gatewayId, slug }) =>
      callUnmountRpc(store, { privateKey, gatewayId, slug, log: logFn, allowUnready: true }),
    wait: (ms) => new Promise((resolve) => setTimeout(resolve, ms)),
    now: () => Date.now(),
    log: logFn,
  });
}

function requireEnv(name: string, why: string): string {
  const value = process.env[name];
  if (!value) {
    throw new Error(`${name} is not set — ${why}. Refusing to start with a guessed default.`);
  }
  return value;
}

function buildDeprovisionUserHandler({ store, logFn, kubeOps, privateKey, deleteHostingSites, userLifecycle, accounts, provisioning }: UserRemovalOptions) {
  return createDeprovisionUserHandler({
    loadCleanupContext: (uid) => loadUserCleanupContext({ store, accounts, product: userLifecycle }, uid),
    unmountFromGateway: createUserDeletionUnmount(store, privateKey, logFn, kubeOps),
    cloudCleanup: buildUserCloudCleanupDeps(store, logFn, deleteHostingSites, userLifecycle, provisioning),
    now: () => Date.now(),
    log: logFn,
  });
}

function createUserHomeServices(store: PlatformStateStore, log: (message: string) => void, journal?: HomeServiceJournal) {
  const homeCopyRequest: ComputeRequest = async ({ url, method, body }) => {
    const auth = new GoogleAuth({ scopes: ["https://www.googleapis.com/auth/cloud-platform"] });
    const client = await auth.getClient();
    const result = await client.request({ url, method, ...(body === undefined ? {} : { data: body }) });
    return { status: result.status, data: result.data };
  };
  const homeJournal: HomeServiceJournal = journal ?? (<T>(what: string, uid: string, action: () => Promise<T>) => runNormalFleetMutation(store, {
    actor: "cowboy", forced: false, what, why: "Migrate the user home without removing its verified source", target: { ownerUid: uid }, preActionStatus: {}, mutation: { action: what }, action,
  }));
  const compute = createGatewayComputeClient(store, log);
  const provider = createUserHomeProvider({ store, projectId: gatewayComputeProjectId(), environment: VM_ENVIRONMENT,
    request: homeCopyRequest, vm: compute, journal: homeJournal });
  return {
    provider,
    compute,
    copy: createHomeCopyClient({ request: homeCopyRequest, projectId: gatewayComputeProjectId(), journal: (what, input, action, resource) => homeJournal(what, input.ownerUid, action, resource) }),
  };
}

function buildUserSignInHosts(log: (message: string) => void) {
  const signInEnv = (name: string) => requireEnv(name, "managing user sign-in to chat and git requires it");
  const gitApiToken = signInEnv("GIT_API_TOKEN");
  return {
    channels: createMattermostChannelHost({
      baseUrl: signInEnv("MM_URL"),
      adminToken: signInEnv("MM_ADMIN_TOKEN"),
      log,
    }),
    git: createGiteaGitHost({ apiBaseUrl: signInEnv("GIT_API_URL"), token: () => gitApiToken, log }),
  };
}

async function assertErasureSlugOwnership(store: PlatformStateStore, { uid, slug }: Pick<UserDataScope, "uid" | "slug">): Promise<void> {
  if (!slug) return;
  const [user, workspace] = await Promise.all([
    store.users.records.findBySlug(slug),
    store.workspaces.records.get(slug),
  ]);
  if ((user && user.uid !== uid) || (workspace && workspace.ownerUid !== uid)) {
    throw new Error("workspace slug belongs to a different owner");
  }
}

export function buildUserCloudCleanupDeps(
  store: PlatformStateStore,
  logFn: (msg: string) => void,
  deleteHostingSites: HostingCleanup | undefined,
  userLifecycle: ProductUserLifecycle | null,
  provisioning: ErasureProvisioning | null = null,
): NukeCloudDeps & {
  channels: Pick<ManagedChannelHost, "erase" | "userExists">;
  remainingUserStorage: (scope: ReturnType<typeof userDataScope>) => Promise<string[]>;
} {
  const cleanupEnv = (name: string) =>
    requireEnv(name, "user erasure cloud cleanup requires it");
  const gitApiUrl = cleanupEnv("GIT_API_URL");
  const gitApiToken = cleanupEnv("GIT_API_TOKEN");
  const git = createGiteaGitHost({
    apiBaseUrl: gitApiUrl,
    token: () => gitApiToken,
    log: logFn,
  });
  const channels = createMattermostChannelHost({
    baseUrl: cleanupEnv("MM_URL"),
    adminToken: cleanupEnv("MM_ADMIN_TOKEN"),
    log: logFn,
  });
  const s3 = createS3UserBlobErasure();
  const gcs = createGcsUserBlobErasure();
  const productData = userLifecycle?.data;
  return {
    git,
    channels,
    deleteUserStorage: async (scope) => {
      if (s3 === undefined && gcs === undefined && productData === undefined) {
        throw new Error(`user blob erasure is not available for BLOB_STORE_BACKEND=${process.env.BLOB_STORE_BACKEND ?? "(unset)"}`);
      }
      await s3?.erase(scope.uid, scope.slug);
      if (gcs) {
        await assertErasureSlugOwnership(store, scope);
        for (const id of scope.chatArtifactIds) {
          const artifact = await store.chatArtifacts.get(id);
          if (artifact && artifact.ownerUid !== scope.uid) throw new Error("artifact ownership changed before storage erasure");
        }
        await gcs.erase(scope);
      }
      await productData?.eraseStorage(scope);
    },
    remainingUserStorage: async (scope) => [
      ...(await s3?.remaining(scope.uid, scope.slug) ?? []),
      ...(await gcs?.remaining(scope) ?? []),
    ],
    markTeardown: (uid) => markCloudTeardown(store, uid),
    eraseUserRecords: (scope) => eraseUserRecords(store, productData, scope),
    ...(provisioning ? { deleteProvisioning: (uid: string) => provisioning.deleteProvisioning(uid) } : {}),
    deleteCredentialSecrets: async (secretNames: string[]) => {
      for (const secretName of secretNames) await deleteSecret(secretName);
    },
    ...(productData
      ? {
          deleteSignIn: (uid: string) => productData.deleteSignIn(uid),
          deleteVmHome: (slug: string) => productData.eraseVmHome(slug),
        }
      : {}),
    ...(GATEWAY_VM_SPEC
      ? {
          deleteVm: async (uid: string) => {
            const runtime = vmGatewayRuntimeRef.current;
            if (!runtime) throw new Error("the VM gateway runtime is not initialised; cannot delete the user's VM");
            const homes = createUserHomeServices(store, logFn);
            await settleInterruptedHomeArchiveForErasure({ store, vm: homes.compute }, uid);
            return eraseUserComputerStorage({
              store, compute: homes.compute, deleteVm: ownerUid => runtime.deleteVm(ownerUid),
              removeStoppedHome: homes.provider.removeStoppedHome, copy: homes.copy,
              remainingOwnerHomes: homes.provider.remainingOwnerHomes, log: logFn,
            }, uid);
          },
        }
      : {}),
    deleteHostingSites,
    log: logFn,
  };
}

export async function callUnmountRpc(
  state: GatewayRuntimeReader,
  opts: {
    privateKey: string;
    gatewayId: string;
    slug: string;
    log: (msg: string) => void;
    tag?: string;
    timeoutMs?: number;
    allowUnready?: boolean;
    migrationId?: string;
    gatewayUrl?: string;
    agentStoreErasure?: import("@octogee/shared/types/fleet-controller").AgentStoreUnmountCoverage;
  },
): Promise<void> {
  const {
    privateKey,
    gatewayId,
    slug,
    log,
    tag = "deprov",
    timeoutMs = MIGRATION_UNMOUNT_TIMEOUT_MS,
  } = opts;

  const url = opts.gatewayUrl ?? await resolveGatewayFleetUrl(state, gatewayId, { allowUnready: opts.allowUnready === true });
  const migrationId = opts.migrationId ?? `${tag}-${Date.now()}-${randomUUID().slice(0, 8)}`;
  const body = JSON.stringify({ migrationId, slug, ...(opts.agentStoreErasure ? { agentStoreErasure: opts.agentStoreErasure } : {}) });
  const path = `/unmount/${gatewayId}`;
  const controller = new AbortController();
  let didTimeout = false;
  const timer = setTimeout(() => {
    didTimeout = true;
    controller.abort();
  }, timeoutMs);
  let resp: Response;
  try {
    resp = await sendSignedFleetHttpWithLegacyFallback(
      privateKey,
      {
        method: "POST",
        path,
        jobId: gatewayScopedJobId(migrationId, gatewayId),
        rawBody: body,
      },
      async (signature) => {
        const res = await fetch(`${url}${path}`, {
          method: "POST",
          headers: {
            "content-type": "application/json",
            [SIGNATURE_HEADER]: signature,
          },
          body,
          signal: controller.signal,
        });
        return {
          status: res.status,
          result: res,
          drain: async () => { await res.body?.cancel().catch(() => {}); },
        };
      },
    );
  } catch (err) {
    if (didTimeout) {
      throw new Error(
        `unmount timed out after ${timeoutMs}ms gatewayId=${gatewayId} slug=${slug}`,
      );
    }
    throw err;
  } finally {
    clearTimeout(timer);
  }
  if (!resp.ok) {
    const text = await resp.text().catch(() => "<no body>");
    throw new Error(`unmount failed: ${resp.status} ${text.slice(0, 200)}`);
  }
  if (opts.agentStoreErasure) assertExactUserUnmountResponse(await resp.json(), migrationId, slug, opts.agentStoreErasure);
  log(`[${tag}] unmount RPC ok gatewayId=${gatewayId} slug=${slug}`);
}

function assertExactUserUnmountResponse(value: unknown, migrationId: string, slug: string, coverage: import("@octogee/shared/types/fleet-controller").AgentStoreUnmountCoverage): void {
  const response = value as import("@octogee/shared/types/fleet-controller").UnmountResponse | null;
  const confirmed = response?.agentStoreErasure;
  const expectedIds = [...coverage.agentIds].sort();
  if (response?.migrationId !== migrationId || response.slug !== slug || confirmed?.podUid !== coverage.podUid ||
      confirmed.durableSource !== coverage.durableSource || !Array.isArray(confirmed.agentIds) || confirmed.agentIds.length !== expectedIds.length ||
      [...confirmed.agentIds].sort().some((id, index) => id !== expectedIds[index])) {
    throw new Error("unmount did not confirm exact user Native cleanup and source pod");
  }
}

async function resolveGatewayFleetUrl(
  state: GatewayRuntimeReader,
  gatewayId: string,
  options?: { allowUnready: boolean },
): Promise<string> {
  const runtime = await state.fleetRegistry.get(gatewayId);
  if (runtime === null) {
    throw new Error(`gateway not registered in glmGateways: ${gatewayId}`);
  }
  if (options?.allowUnready) return resolveMigrationRecoveryUrl({
    namespace: NAMESPACE, gatewayId, port: FLEET_CONTROLLER_PORT,
    runCommand: createSubprocessCommandRunner(),
    resolveGatewayVm: async () => gatewayVmAddress(runtime),
  });
  return gatewayFleetBaseUrl({ runtimeDoc: runtime, gatewayId, namespace: NAMESPACE, port: FLEET_CONTROLLER_PORT });
}

// A pending Helm release is auto-recoverable only for a RUNNING durable root
// whose runtime is not marked failed — a paused root's pending state may be an
// intentional scale-to-zero mid-flight, and a failed runtime needs an operator.
export async function isRecoverableGatewayRelease(
  state: GatewayStateReader,
  gatewayId: string,
): Promise<boolean> {
  const authorization = await readGatewayAuthorizationInStore(state, gatewayId);
  if (!authorization || authorization.gateway.desiredStatus !== "running") return false;
  return (await state.fleetRegistry.get(gatewayId))?.lifecycle !== "failed";
}

export async function resolveGatewayPlacement(
  state: GatewayStateReader,
  toGatewayId: string,
): Promise<
  | { ok: true; revisionId: string; release: number | null; gatewayClass: GatewayClass; ephemeralHome?: true; agentStoreShardId?: string }
  | { ok: false; reason: "no-live-revision" | "revision-not-ready"; blocker?: string }
  | null
> {
  const authorization = await readGatewayAuthorizationInStore(state, toGatewayId);
  if (!authorization) return null;
  const gateway = authorization.gateway as DurableGateway;
  if (gateway.desiredStatus !== "running") {
    return { ok: false, reason: "revision-not-ready" };
  }
  const runtime = await state.fleetRegistry.get(toGatewayId);
  const blocker = gateway.gatewayClass === "isolated" ? runtime?.lastError?.message : null;
  const rejected = (reason: "no-live-revision" | "revision-not-ready") =>
    ({ ok: false as const, reason, ...(blocker ? { blocker } : {}) });
  if (gateway.liveRelease == null) return rejected("no-live-revision");
  if (runtime?.lifecycle !== "serving") return rejected("revision-not-ready");
  return {
    ok: true,
    revisionId: toGatewayId,
    release: gateway.liveRelease,
    ...(gateway.allocation?.ephemeralHomeGiB === undefined ? {} : { ephemeralHome: true as const }),
    ...(gateway.agentStoreShardId != null ? { agentStoreShardId: gateway.agentStoreShardId } : {}),
    gatewayClass: resolveGatewayClass({
      gatewayClass: gateway.gatewayClass ?? undefined,
      profile: gateway.profile ?? undefined,
      imageProfile: gateway.imageProfile ?? undefined,
    }),
  };
}

export async function resolveLiveRevisionAsSource(
  state: GatewayStateReader,
  gatewayId: string,
): Promise<{
  revisionId: string;
  release: number;
  epoch?: number;
  assignmentMode: "unassigned-live";
  rootUpdatedAt: number;
  gatewayClass?: GatewayClass;
  agentStoreShardId?: string;
} | null> {
  const authorization = await readGatewayAuthorizationInStore(state, gatewayId);
  if (!authorization) return null;
  const gateway = authorization.gateway as DurableGateway;
  if (
    gateway.desiredStatus !== "running" ||
    typeof gateway.liveRelease !== "number" ||
    gateway.desiredRelease !== gateway.liveRelease ||
    typeof gateway.updatedAt !== "number"
  ) {
    return null;
  }
  const ready = await isServingRuntime(state, gatewayId);
  return ready
    ? {
        revisionId: gatewayId,
        release: gateway.liveRelease,
        assignmentMode: "unassigned-live",
        rootUpdatedAt: gateway.updatedAt,
        ...(gateway.gatewayClass ? { gatewayClass: gateway.gatewayClass } : {}),
        ...(gateway.agentStoreShardId != null ? { agentStoreShardId: gateway.agentStoreShardId } : {}),
      }
    : null;
}

export async function resolveSourceRevision(
  state: GatewayStateReader,
  uid: string,
  gatewayId: string,
): Promise<{
  revisionId: string;
  release: number;
  epoch?: number;
  assignmentMode: "assigned" | "unassigned-live";
  rootUpdatedAt?: number;
  gatewayClass?: GatewayClass;
  agentStoreShardId?: string;
} | null> {
  const assignment = await state.gateways.assignments.get(gatewayId, uid);
  if (!assignment) return resolveLiveRevisionAsSource(state, gatewayId);
  const authorization = await readGatewayAuthorizationInStore(state, gatewayId);
  if (!authorization) return null;
  const gateway = authorization.gateway as DurableGateway;
  if (
    (gateway.desiredStatus !== "running" && gateway.desiredStatus !== "draining") ||
    assignment.gatewayId !== gatewayId
  ) {
    return null;
  }
  if (typeof gateway.liveRelease !== "number") return null;
  const ready = await isServingRuntime(state, gatewayId);
  if (!ready) return null;
  return {
    revisionId: gatewayId,
    release: gateway.liveRelease,
    epoch: assignment.epoch,
    assignmentMode: "assigned",
    ...(gateway.gatewayClass ? { gatewayClass: gateway.gatewayClass } : {}),
    ...(gateway.agentStoreShardId != null ? { agentStoreShardId: gateway.agentStoreShardId } : {}),
  };
}

import type { RuntimeConfigRestoreOmission } from "@octogee/shared/types/fleet-controller";
import { type ScheduleTransferDoc } from "@octogee/shared/types/fleet-controller";
import { type GatewayRuntime, type UserMigrationV2GatewayRootFence } from "@octogee/shared/types/glm";
import { type AssignmentSource, type AssignmentState } from "@octogee/shared/types/gateway-releases";
import type { FleetBrokerUserRestoreAuthority } from "@octogee/shared/types/fleet-broker";
import { type WorkspaceMigrationPhase } from "@octogee/shared/types/workspace-migration";
import { type SizingKeyReader } from "./sizing-key.js";
import { type PlacementOwnerFence } from "./placement-automation-owner.js";
import type { PlatformUserRecord, GatewayAssignment, GatewayRoot, PlatformStateStore, PlatformStateTransaction, Stored } from "./platform-state/index.js";
type Data = Record<string, unknown>;
type User = Stored<PlatformUserRecord>;
type Assignment = Stored<GatewayAssignment>;
export interface FleetStateDeps {
    store: PlatformStateStore;
    now?: () => Date;
    log?: (msg: string) => void;
}
export interface CutoverDeps extends FleetStateDeps {
    readSizingKey: SizingKeyReader;
}
export declare class FleetStatePreconditionError extends Error {
    constructor(message: string);
}
export declare function setWorkspaceMigrationPhase(deps: FleetStateDeps, params: {
    uid: string;
    sourceGatewayId: string;
    operationId: string;
    phase: WorkspaceMigrationPhase;
}): Promise<void>;
export interface WorkspaceMigrationPreparationParams {
    uid: string;
    sourceGatewayId: string;
    operationId: string;
    sourceAssignmentMode: "assigned" | "unassigned-live";
    sourceRelease: number;
    sourceEpoch: number;
    sourceRootUpdatedAt?: number;
}
export interface WorkspaceMigrationRecoveryParams {
    uid: string;
    sourceGatewayId: string;
    operationId: string;
    sourceEpoch: number;
    claimStartedAt: number;
}
export interface WorkspaceMigrationSourcePreparationParams extends WorkspaceMigrationRecoveryParams {
    slug: string;
    targetGatewayId: string;
}
export declare function assertWorkspaceMigrationSourcePreparationAuthority(deps: FleetStateDeps, params: WorkspaceMigrationSourcePreparationParams): Promise<void>;
export declare function assertWorkspaceMigrationRecoveryAuthority(deps: FleetStateDeps, params: WorkspaceMigrationRecoveryParams): Promise<void>;
export declare function userActivationRecoveryTargetMatches(params: {
    operationId: string;
    input: Record<string, unknown>;
    openclaw: Record<string, unknown>;
    sourceEpoch: number;
    targetRoot: unknown;
}): boolean;
export declare function completeWorkspaceMigrationRecovery(deps: FleetStateDeps, params: WorkspaceMigrationRecoveryParams): Promise<void>;
export declare function sharedRecoveryTargetCleaned(input: Record<string, unknown>, schedulerHandoff: unknown): boolean;
export declare function retiredTargetSourceRecovery(input: Record<string, unknown>, schedulerHandoff: unknown): boolean;
export declare function isolatedTargetBelongsToUser(targetRoot: unknown, input: Record<string, unknown>): boolean;
export declare function clearWorkspaceMigrationPreparation(deps: FleetStateDeps, params: WorkspaceMigrationPreparationParams): Promise<void>;
export declare function clearRetiredUserActivationPreparation(deps: FleetStateDeps, params: {
    uid: string;
    targetGatewayId: string;
    generation: number;
    retirementOperationId: string;
}): Promise<boolean>;
export interface UserRestoreInput {
    fromGatewayId: string;
    uid: string;
    slug: string;
    gatewayId: string;
    assignmentEpoch: number;
    operationId: string;
    claimStartedAt: number;
    attemptId: string;
}
interface UserRestoreAuthority {
    user: User;
    operation: Data;
    gateway: Stored<GatewayRoot> | null;
    assignment: Assignment;
    excludedSource: Assignment | null;
}
export declare function resumedRestoreIntent(current: Pick<UserRestoreAuthority, "operation" | "user">, input: Omit<UserRestoreInput, "attemptId">): UserRestoreInput & {
    dispatchClaimStartedAt: number;
};
export declare function readUserRestoreAuthoritySnapshot(deps: Pick<FleetStateDeps, "store"> & {
    now?: FleetStateDeps["now"];
}, scope: {
    uid: string;
    slug: string;
    gatewayId: string;
}): Promise<FleetBrokerUserRestoreAuthority | undefined>;
export declare function hasBoundFreshBuilderRestoreStores(tx: PlatformStateTransaction, scope: {
    authority: FleetBrokerUserRestoreAuthority;
    targetInstanceId: string;
    now: number;
}): Promise<boolean>;
export declare function beginUserRestore(deps: FleetStateDeps, input: UserRestoreInput, options?: {
    resume?: boolean;
}): Promise<UserRestoreInput>;
export declare function acknowledgeUserRestore(deps: FleetStateDeps, input: UserRestoreInput): Promise<void>;
export interface CutoverCommitParams {
    uid: string;
    slug: string;
    toGatewayId: string;
    fromGatewayId: string;
    flipMirror: boolean;
    assignment: {
        source: AssignmentSource;
        updatedByOperationId: string | null;
    } | null;
    userMigrationV2Fence?: {
        claimStartedAt?: number;
        operationId: string;
        migrationId: string;
        uid: string;
        slug: string;
        sourceGatewayId: string;
        sourceEpoch: number;
        sourceRelease: number;
        sourceAssignmentMode: "assigned" | "unassigned-live";
        sourceRootFence: UserMigrationV2GatewayRootFence;
        targetGatewayId: string;
        targetRelease: number;
        targetRootFence: UserMigrationV2GatewayRootFence;
    };
    automatic?: boolean;
}
export declare function legacyForwardRecoveryMatches(operationId: string, input: Record<string, unknown>, handoff: Record<string, unknown>): boolean;
export declare function migrationCancellationDeferred(operation: Record<string, unknown>, operationId: string): boolean;
export declare function commitCutoverAtomic(deps: CutoverDeps, params: CutoverCommitParams): Promise<void>;
export interface UnavailableGatewayRecoveryParams {
    requireOwner: PlacementOwnerFence;
    operationId: string;
    kind: "recover-shared-customer";
    uid: string;
    slug: string;
    fromGatewayId: string;
    toGatewayId: string;
    expectedSourceEpoch: number;
    sharedGatewayIds: readonly string[];
    targetHeartbeatMaxAgeMs: number;
    validateTarget?: (context: UnavailableGatewayRecoveryTargetValidationContext) => Promise<void>;
    validateSource?: (context: UnavailableGatewayRecoverySourceValidationContext) => Promise<void>;
}
export interface UnavailableGatewayRecoverySourceValidationContext {
    transaction: PlatformStateTransaction;
    sourceGatewayId: string;
    sourceDesiredRelease: number | null;
    sourceLiveRelease: number | null;
    sourceHeartbeatAt: number | null;
    sourceUpdatedAt: number | null;
    sourceRuntime: GatewayRuntime;
}
export interface UnavailableGatewayRecoveryTargetValidationContext {
    transaction: PlatformStateTransaction;
    targetGatewayId: string;
    targetRoot: Record<string, unknown>;
    targetRuntime: Record<string, unknown>;
}
export interface DisklessTargetRelease {
    release: number;
    openclawSourceSha: string;
    payloadHash: string;
}
export interface DisklessSharedRecoveryInput {
    targetRelease: DisklessTargetRelease;
    freshPreflight?: {
        configRevision: string;
        targetPodUid: string;
        configOmissions: RuntimeConfigRestoreOmission[];
    };
    operationId: string;
    migrationId: string;
    claimStartedAt: number;
    uid: string;
    slug: string;
    fromGatewayId: string;
    toGatewayId: string;
}
export interface DisklessSharedRestore {
    targetRelease: DisklessTargetRelease;
    targetEpoch: number;
    restorePending: boolean;
    workspaceCommits: Readonly<Record<string, string>>;
    scheduler: NonNullable<ScheduleTransferDoc["nativeExport"]>;
    freshPreflight?: NonNullable<DisklessSharedRecoveryInput["freshPreflight"]>;
}
export declare function readDisklessSharedFreshPreflight(deps: FleetStateDeps, input: DisklessSharedRecoveryInput): Promise<{
    configRevision: string;
    targetPodUid: string;
} | null>;
export declare function commitDisklessSharedRecovery(deps: FleetStateDeps, input: DisklessSharedRecoveryInput): Promise<DisklessSharedRestore>;
export declare function readDisklessActivationWriterExcluded(store: PlatformStateStore, input: {
    uid: string;
    slug: string;
    gatewayId: string;
    claim: {
        operationId: string;
        startedAt: number;
    };
}): Promise<boolean>;
export declare function commitUnavailableGatewayRecoveryAtomic(deps: FleetStateDeps, params: Omit<UnavailableGatewayRecoveryParams, "requireOwner">): Promise<{
    operationId: string;
}>;
export declare function commitUnavailableGatewayRecoveryInTransaction(tx: PlatformStateTransaction, params: UnavailableGatewayRecoveryParams, now: number): Promise<"committed" | "already-committed">;
export interface RecoveredDisposableRuntimeResetParams {
    requireOwner: PlacementOwnerFence;
    operationId: string;
    previousRecoveryOperationId: string;
    uid: string;
    slug: string;
    targetGatewayId: string;
    expectedAssignmentEpoch: number;
    sharedGatewayIds: readonly string[];
    targetHeartbeatMaxAgeMs: number;
}
export declare function commitRecoveredDisposableRuntimeResetAtomic(deps: FleetStateDeps, params: Omit<RecoveredDisposableRuntimeResetParams, "requireOwner">): Promise<{
    operationId: string;
}>;
export declare function commitRecoveredDisposableRuntimeResetInTransaction(tx: PlatformStateTransaction, params: RecoveredDisposableRuntimeResetParams, now: number): Promise<"committed" | "already-committed">;
export interface MarkAssignmentStateParams {
    gatewayId: string;
    uid: string;
    state: AssignmentState;
    slug?: string;
    epoch?: number;
    updatedByOperationId?: string;
    createIfMissing?: boolean;
    expected?: {
        state: AssignmentState;
        updatedByOperationId: string | null;
        updatedAt?: number;
    };
    automatic?: boolean;
    advanceEpoch?: boolean;
    clearSharedSurgeForwardRecovery?: {
        operationId: string;
        targetPodUid: string;
        receivingPodUid: string;
    };
}
interface SharedSurgeForwardRecoveryParams {
    gatewayId: string;
    uid: string;
    slug: string;
    epoch: number;
    operationId: string;
    targetPodUid: string;
    expectedUpdatedAt: number;
}
export declare function markSharedSurgeForwardRecovery(deps: FleetStateDeps, params: SharedSurgeForwardRecoveryParams): Promise<void>;
export declare function rebindSharedSurgeForwardRecovery(deps: FleetStateDeps, params: SharedSurgeForwardRecoveryParams & {
    expectedReceivingPodUid: string;
    receivingPodUid: string;
}): Promise<void>;
export declare function markAssignmentState(deps: FleetStateDeps, params: MarkAssignmentStateParams): Promise<void>;
export declare function markAssignmentStateInTransaction(tx: PlatformStateTransaction, params: MarkAssignmentStateParams, now: number): Promise<void>;
export { assertHeldNativeReturnRepairClaim, completeHeldNativeReturnRepair, heldNativeReturnBlocksDestination, heldNativeReturnBlocksOwnerDestination, requestHeldNativeReturnRepair, readHeldNativeReturnForTargetExclusion, readHeldNativeReturnForTargetMaintenance, reserveNativeReturnTargetDrain, nativeReturnAllowsSharedDeparture, readHeldNativeReturnForRetiredTargetCompensation, readNativeReturnSharedDrains, HeldNativeReturnConflict, reserveHeldNativeOfflineSource, readReservedHeldNativeOfflineSource, bindHeldNativeStoppedOriginal, assertHeldNativeOfflineSourceClaim, assertHeldNativeOfflineSourceClaimable, assertPendingHeldNativeOfflineProjection, recordHeldNativeOfflineStage, recordHeldNativeOriginalRestart, HELD_NATIVE_OFFLINE_SOURCE_FENCE_KIND, type HeldNativeReturnAuthority, type HeldNativeReturnSelection, type HeldNativeReturnSourceProof, type HeldNativeStoppedOriginalWitness, type HeldNativeOriginalRestartWitness, } from "./held-native-return-repair.js";
export { assertSharedInertEmptyPeerHeld, assertSharedInertEmptyPeerRestorable, holdSharedInertEmptyPeer, releaseSharedInertEmptyPeer, type SharedInertEmptyPeerScope, acquireSharedHeldReturnMaintenance, advanceSharedHeldReturnMaintenance, assertSharedHeldReturnMaintenance, authorizeSharedInertMaintenance, assertSharedInertPreLaunch, authorizeSharedInertStockLaunch, readAuthorizedSharedInertStock, rollbackSharedInertBeforeStock, type SharedInertMaintenancePriorProof, type SharedInertMaintenanceCommonProof, assertSharedHeldReturnMaintenanceReserved, assertSharedHeldReturnMaintenanceUnfenced, completeSharedHeldReturnMaintenance, readSharedHeldReturnMaintenanceDispatch, readSharedHeldReturnMaintenanceTerminal, resumeSharedHeldReturnMaintenance, stageSharedHeldReturnMaintenanceRelease, withdrawSharedHeldReturnMaintenance, type ObservedSharedMaintenanceHelm, SHARED_HELD_RETURN_MAINTENANCE, SharedHeldReturnMaintenanceConflict, type SharedHeldReturnMaintenanceAdmin, type SharedHeldReturnMaintenanceAdmission, type SharedHeldReturnMaintenanceClaim, type SharedHeldReturnMaintenanceCommand, type SharedHeldReturnMaintenanceDispatch, type SharedHeldReturnMaintenancePlan, type SharedHeldReturnMaintenanceResult, type SharedHeldReturnMaintenanceWithdrawal, } from "./shared-held-return-maintenance.js";
export { NATIVE_RETURN_TARGET_EXCLUSION, nativeReturnTargetExclusionId, nativeReturnTargetDenied, nativeReturnSharedStoreHandoffDenied, readNativeOldTargetRetirement, readNativeReturnTargetDrain, type NativeOldTargetRetirement } from "./native-return-target-deny.js";
export { parseScheduleCheckpoint, parseWorkspaceCheckpoint, recordGatewayScheduleCheckpoint, recordGatewayWorkspaceCheckpoint, unsettledUserFences } from "./gateway-schedule-checkpoint.js";

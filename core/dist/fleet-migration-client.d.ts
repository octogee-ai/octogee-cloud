import type { IsolatedConfigPreflightScope } from "@octogee/shared/types/fleet-broker";
import { type ScheduleCheckRequestBody, type ScheduleCheckResult, type ScheduleRemoveRequestBody, type ScheduleRemoveResult, type ScheduleRestoreRequestBody, type ScheduleRestoreResult, type ScheduleSnapshotRequestBody, type ScheduleSnapshotResult, type ScheduleTransferRequestBody, type SchedulerMigrationRequestBody, type SchedulerMigrationResult, type ExportPathsResponse, type FlushGatewayResponse, type HeldNativeSourceBinding, type HeldNativeSourceReconcileProof, type ImportResponse, type MigrationProgressRequestBody, type MigrationTransferMode, type QuiesceResponse, type RestoreMigrationResponse, type UnmountResponse, type VerifyMigrationResponse } from "@octogee/shared/types/fleet-controller";
import type { FleetBrokerProjectCheckoutScope, FleetBrokerUserSnapshot } from "@octogee/shared/types/fleet-broker";
import type { MigrationSyncMode } from "./fleet-migration.js";
export interface MigrationClientTimeouts {
    quiesceMs?: number;
    transferMs?: number;
    unmountMs?: number;
    verifyMs?: number;
}
export interface MigrationClientDeps {
    privateKey: string;
    resolveGatewayUrl: (gatewayId: string) => string;
    fetch?: typeof globalThis.fetch;
    log?: (msg: string) => void;
    timeouts?: MigrationClientTimeouts;
    prepareAgentStores?: (gatewayId: string, slug: string) => Promise<void>;
    prepareFreshAgentStores?: (authority: NonNullable<FleetBrokerUserSnapshot["restoreAuthority"]>) => Promise<void>;
    resolveTransferAttemptForCleanup?: (input: Parameters<MigrationClient["abortImport"]>[0]) => Promise<string | undefined>;
    transferState: MigrationClient["transferState"];
}
interface GatewayAddress {
    gatewayId: string;
    transportId?: string;
}
export interface CleanWorkspaceAnchor {
    commit: string;
    remoteCommit: string;
    clean: true;
    projectCommits?: Record<string, string>;
}
export type QuiesceMigrationResponse = QuiesceResponse & {
    cleanWorkspaceAnchor?: CleanWorkspaceAnchor;
};
export type FlushMigrationResponse = FlushGatewayResponse & {
    anchorOnly?: boolean;
    workspaceAnchorCommit?: string;
    workspaceAnchorProjectCommits?: Record<string, string>;
};
export type TransferImportResponse = ImportResponse & {
    anchorOnly?: boolean;
    workspaceAnchorCommit?: string;
    workspaceAnchorProjectCommits?: Record<string, string>;
};
export interface MigrationClient {
    abortImport(opts: {
        migrationId: string;
        gatewayId: string;
        slug: string;
        mode: MigrationSyncMode;
    }): Promise<void>;
    scheduler(opts: SchedulerMigrationRequestBody & {
        gatewayId: string;
        transportId?: string;
    }): Promise<SchedulerMigrationResult>;
    schedules(opts: ScheduleSnapshotRequestBody & GatewayAddress): Promise<ScheduleSnapshotResult>;
    schedules(opts: ScheduleRestoreRequestBody & GatewayAddress): Promise<ScheduleRestoreResult>;
    schedules(opts: ScheduleRemoveRequestBody & GatewayAddress): Promise<ScheduleRemoveResult>;
    schedules(opts: ScheduleCheckRequestBody & GatewayAddress): Promise<ScheduleCheckResult>;
    schedules(opts: ScheduleTransferRequestBody & GatewayAddress): Promise<ScheduleTransferResult>;
    sourceActivationReadiness(opts: GatewayAddress & {
        migrationId: string;
        slug: string;
    }): Promise<"ready" | "unavailable" | "unsupported">;
    resume(opts: {
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        slug: string;
        role?: "target";
        requireExactAcknowledgement?: boolean;
    }): Promise<void>;
    resumeFreshTarget(opts: GatewayAddress & {
        migrationId: string;
        slug: string;
        assignmentEpoch: number;
        phase: "check-support" | "ensure-process" | "activate";
    }): Promise<void>;
    listExportPaths(opts: GatewayAddress & {
        migrationId: string;
        slug: string;
        mode: MigrationTransferMode;
    }): Promise<ExportPathsResponse["sources"]>;
    quiesce(opts: {
        stopMattermost?: boolean;
        schedulerHandoff?: boolean;
        schedulerMigrationId?: string;
        retainNonportable?: boolean;
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        slug: string;
        timeoutMs?: number;
    }): Promise<QuiesceMigrationResponse>;
    flushGateway(opts: {
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        slug: string;
        reason: string;
        expectedSystemConfigCommit?: string;
        anchorOnly?: boolean;
        expectedWorkspaceCommit?: string;
        expectedProjectCommits?: Record<string, string>;
    }): Promise<FlushMigrationResponse>;
    restoreTarget(opts: {
        resume?: boolean;
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        uid: string;
        slug: string;
        snapshot: FleetBrokerUserSnapshot;
        workspaceCommits?: Readonly<Record<string, string>>;
        expectedSystemConfigCommit?: string;
        freshRuntimeStores?: true;
    }): Promise<RestoreMigrationResponse>;
    transferState(opts: {
        migrationId: string;
        fromGatewayId: string;
        toGatewayId: string;
        fromTransportId?: string;
        toTransportId?: string;
        slug: string;
        mode?: MigrationSyncMode;
        includeActivationManifest?: boolean;
        preserveSource?: true;
        projectCheckoutScope?: FleetBrokerProjectCheckoutScope;
        anchorOnly?: boolean;
        workspaceAnchorCommit?: string;
        workspaceAnchorProjectCommits?: Record<string, string>;
        reportImport?: (status: "running" | "done" | "failed", at: number) => Promise<void>;
    }): Promise<TransferImportResponse>;
    verifyTarget(opts: {
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        slug: string;
    }): Promise<VerifyMigrationResponse>;
    unmount(opts: {
        migrationId: string;
        gatewayId: string;
        transportId?: string;
        slug: string;
    }): Promise<UnmountResponse>;
}
export interface MigrationRpcErrorOptions {
    details?: unknown;
    status?: number;
    code?: string;
    retryable?: boolean;
}
export declare class MigrationRpcError extends Error {
    readonly details?: unknown;
    readonly status?: number;
    readonly code?: string;
    readonly retryable: boolean | undefined;
    constructor(message: string, options?: MigrationRpcErrorOptions);
}
export declare class MigrationDrainPendingError extends Error {
    readonly retryable = true;
}
export declare class MigrationTransportError extends Error {
    readonly retryable = true;
    constructor(message: string, options?: {
        cause?: unknown;
    });
}
export declare function isDefinitiveConfigRpcRejection(error: unknown): boolean;
export interface DurableRebuildPreflightReply {
    configRevision: string;
    skippedSettings: {
        path: string;
        reason: "target_rejected";
    }[];
}
export declare class SharedRuntimeReentryUnavailableError extends Error {
    name: string;
}
type DurablePreflightAddress = {
    migrationId: string;
    gatewayUrl: string;
    privateKey: string;
    gatewayId: string;
    fetch?: typeof globalThis.fetch;
};
export declare function assertSharedDurableSourceCapability(input: DurablePreflightAddress & {
    uid: string;
    slug: string;
    sourcePodUid: string;
    sourceOpenClawSourceSha: string;
}): Promise<void>;
export declare function assertSharedFreshRuntimeEligibility(input: DurablePreflightAddress & {
    uid: string;
    slug: string;
    targetPodUid: string;
    targetOpenClawSourceSha: string;
}): Promise<void>;
export declare function requestDurableRebuildPreflight(input: {
    migrationId: string;
    gatewayUrl: string;
    privateKey: string;
    gatewayId: string;
    uid: string;
    slug: string;
    expectedSystemConfigCommit: string;
    targetOpenClawSourceSha: string;
    isolatedCandidate?: IsolatedConfigPreflightScope;
    disklessShared?: {
        fromGatewayId: string;
        claimStartedAt: number;
        targetRelease: {
            release: number;
            openclawSourceSha: string;
            payloadHash: string;
        };
    };
    plannedShared?: {
        fromGatewayId: string;
        claimStartedAt: number;
        targetPodUid: string;
        targetRelease: {
            release: number;
            openclawSourceSha: string;
            payloadHash: string;
        };
    };
    fetch?: typeof globalThis.fetch;
}): Promise<DurableRebuildPreflightReply>;
export { reconcileHeldNativeSource } from "./held-native-source-reconcile.js";
export declare function requestHeldNativeSourceReconcile(input: {
    binding: HeldNativeSourceBinding;
    sourceUrl: string;
    privateKey: string;
    fetch?: typeof globalThis.fetch;
}): Promise<HeldNativeSourceReconcileProof>;
export declare function createMigrationClient(deps: MigrationClientDeps): MigrationClient;
type ScheduleTransferResult = ScheduleSnapshotResult | ScheduleRestoreResult | ScheduleRemoveResult | ScheduleCheckResult;
export declare function reportMigrationProgress(deps: Pick<MigrationClientDeps, "privateKey" | "resolveGatewayUrl" | "fetch">, gatewayId: string, body: MigrationProgressRequestBody): Promise<void>;

export { builderHasActiveEnvironmentRollout, builderHasDurableReleaseSelection, builderHasPreparedRebuildDestination } from "./environment-builder-rollout.js";
import { type NativeScheduleCheckpoint, type RuntimeConfigRestoreOmission } from "@octogee/shared/types/fleet-controller";
import { readDurableRebuildCandidateHome } from "./durable-rebuild-home.js";
export { durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, durableRebuildPreparationExpired, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import type { GatewayRoot, OperationRecord, PlatformStateStore, PlatformStateTransaction, Stored } from "./platform-state/index.js";
export declare class DurableRebuildApprovalChangedError extends Error {
    name: string;
}
export declare class SharedRetirementJournalMissingError extends Error {
    name: string;
}
export interface DurableRebuildRequest {
    operationId: string;
    claimStartedAt: number;
    uid: string;
    slug: string;
    fromGatewayId: string;
    toGatewayId: string;
    expectedSourceEpoch: number;
    targetRelease: {
        release: number;
        openclawSourceSha: string;
        payloadHash: string;
    };
    approvedConfigRevision: string;
    approvedWorkspaceCheckpoint: string;
    approvedScheduleCheckpoint: string;
    approvedConfigOmissions: RuntimeConfigRestoreOmission[];
    approvedHeldScheduleIds: string[];
    sourceInstanceId?: string;
    sourcePodUid?: string;
    wakeLease?: {
        leaseId: string;
        generation: number;
    };
    targetInstanceId: string;
}
export interface DurableRebuildVm {
    name: string;
    zone: string;
    instanceId: string;
}
export type DurableRebuildWriter = DurableRebuildVm | {
    podUid: string;
};
export type DurableRebuildExcludedSource = DurableRebuildVm | {
    podUid: string;
    excludedAgentIds: string[];
};
export declare const SHARED_REBUILD_ROUTING_FALLBACK_AGENT_ID = "octogee-unmatched-route";
export declare function readSharedRebuildAgentIds(state: Pick<PlatformStateStore, "users">, uid: string, slug: string): Promise<string[]>;
export interface DurableRebuildWriters {
    source: DurableRebuildWriter;
    target: DurableRebuildVm;
}
export declare function durableWorkspaceApprovalHash(commits: Readonly<Record<string, string>>): string;
export declare function durableScheduleApprovalHash(snapshot: NativeScheduleCheckpoint): string;
export interface DurableRebuildDisks {
    sourceHomeDiskId?: string;
    sourceBootDiskId?: string;
    targetHomeDiskId: string;
    targetBootDiskId: string;
}
export interface DurableRebuildRestore {
    targetEpoch: number;
    restorePending: boolean;
    expectedSystemConfigCommit: string;
    workspaceCommits: Readonly<Record<string, string>>;
    schedule: NativeScheduleCheckpoint;
    schedulerMigrationId?: string;
    schedulerActivated?: true;
}
export declare function normalizeDurableConfigOmissions(value: unknown): RuntimeConfigRestoreOmission[] | null;
export declare function readDurableRebuildRequest(op: Pick<OperationRecord, "id" | "startedAt" | "input">): DurableRebuildRequest;
export declare function readDurableRebuildProgress(store: PlatformStateStore, input: DurableRebuildRequest, allowCancelled?: boolean): Promise<{
    saved: boolean;
    reserved: boolean;
    disks: DurableRebuildDisks | undefined;
    exclusion: {
        podUid: string;
        excludedAgentIds: string[];
    } | undefined;
    restorePending: boolean;
    writers: {
        source: DurableRebuildWriter;
        target: DurableRebuildVm;
    };
}>;
export declare function setDurableRebuildSourceAdmission(store: PlatformStateStore, input: DurableRebuildRequest, writer: DurableRebuildWriter, gate: "quiescing" | "serving", now: number): Promise<void>;
export declare function saveDurableRebuild(store: PlatformStateStore, input: DurableRebuildRequest, checkpoint: {
    writers: DurableRebuildWriters;
    disks: DurableRebuildDisks;
    flushStartedAt: number;
    systemConfigCommit: string;
    scheduleSnapshot: unknown;
}, now: number): Promise<void>;
export declare function assertPlannedRebuildReclaim(tx: PlatformStateTransaction, op: Stored<OperationRecord>): Promise<void>;
export declare function reserveDurableRebuild(store: PlatformStateStore, input: DurableRebuildRequest, excludedSource: DurableRebuildExcludedSource, now: number): Promise<DurableRebuildRestore>;
export declare function recordDurableRebuildTargetProgress(store: PlatformStateStore, input: DurableRebuildRequest, phase: "scheduler-activated" | "serving", now: number): Promise<void>;
type SharedRebuildRelease = DurableRebuildRequest["targetRelease"];
type AutomaticSharedClaim = {
    operationId: string;
    claimStartedAt: number;
};
export declare function saveAutomaticSharedRebuild(store: PlatformStateStore, claim: AutomaticSharedClaim, checkpoint: AutomaticSharedCheckpoint, now?: number): Promise<Readonly<Record<string, unknown>> | {
    kind: string;
    sourceEpoch: number;
    expectedSystemConfigCommit: string;
    workspaceCommits: Readonly<Record<string, string>>;
    flushStartedAt: number;
    savedAt: number;
}>;
type AutomaticSharedCheckpoint = {
    flushStartedAt: number;
    systemConfigCommit: string;
    scheduleSnapshot: unknown;
};
export declare function reserveAutomaticSharedRebuild(store: PlatformStateStore, claim: AutomaticSharedClaim, exclusion: {
    podUid: string;
    excludedAgentIds: string[];
}, now?: number): Promise<DurableRebuildRestore>;
export declare function recordAutomaticSharedPreflight(store: PlatformStateStore, claim: AutomaticSharedClaim, report: {
    configRevision: string;
    skippedSettings: unknown;
}, now?: number): Promise<void>;
export declare function beginAutomaticSharedExclusion(store: PlatformStateStore, claim: AutomaticSharedClaim, now?: number): Promise<{
    podUid: string;
    excludedAgentIds: string[];
}>;
export declare function recordAutomaticSharedSourceExclusion(store: PlatformStateStore, claim: AutomaticSharedClaim, exclusion: {
    podUid: string;
    excludedAgentIds: string[];
}, now?: number): Promise<void>;
export declare const SHARED_ROLLBACK_RETRY_MUTATION = "retry-rolled-back-shared-rebuild";
export declare class SharedRebuildRetryRefused extends Error {
    name: string;
}
export declare function retryRolledBackSharedRebuild(tx: PlatformStateTransaction, { operationId, auditId, now, }: {
    operationId: string;
    auditId?: string;
    now: number;
}): Promise<{
    operationId: string;
    retryOperationId: string;
}>;
export declare function isCompensatedSharedRebuildRetryParent(tx: PlatformStateTransaction, child: Stored<OperationRecord>, parent: Stored<OperationRecord>): Promise<boolean>;
export declare function armAutomaticSharedRebuild(store: PlatformStateStore, claim: AutomaticSharedClaim, selection: {
    sourceAssignmentEpoch: number;
    source: {
        podUid: string;
        podName: string;
        release: SharedRebuildRelease;
    };
    target: {
        podUid: string;
        podName: string;
        release: SharedRebuildRelease;
    };
}, now?: number): Promise<void>;
export declare function setAutomaticSharedSourceRollback(store: PlatformStateStore, claim: AutomaticSharedClaim, phase: "start" | "complete", now?: number): Promise<boolean>;
export declare const PARKED_DURABLE_REBUILD_ROLLBACK_FENCE = "parked-durable-rebuild-rollback";
export declare class DurableRebuildRollbackRefused extends Error {
    name: string;
}
interface DurableRebuildRollbackPlan {
    operationId: string;
    uid: string;
    sourceGatewayId: string;
    targetGatewayId: string;
    sourceAssignmentEpoch: number;
    targetAssignmentEpoch: number;
    parkedAt: number;
}
type DurableRebuildRollbackPhase = "armed" | "target-excluded" | "scheduler-resumed" | "ingress-resumed" | "complete";
interface DurableRebuildRollbackReceipt {
    plan: DurableRebuildRollbackPlan;
    auditId: string;
    phase: DurableRebuildRollbackPhase;
    startedAt: number;
    sourceRelease: number;
    sourcePayloadHash: string;
    sourceOpenClawBuild: string;
    sourceStoreInventoryHash: string;
    targetExclusion?: DurableRebuildRollbackExclusion;
}
interface DurableRebuildRollbackExclusion {
    instanceId: string;
    bootDiskId: string;
    homeDiskId: string;
    status: "TERMINATED";
    observedAt: number;
}
interface DurableRebuildRollbackRequest {
    operationId: string;
    now: number;
    approval?: Omit<DurableRebuildRollbackPlan, "operationId"> & {
        actor: string;
        reason: string;
        auditId: string;
    };
}
export declare function requestDurableRebuildRollback(tx: PlatformStateTransaction, { operationId, now, approval }: DurableRebuildRollbackRequest): Promise<DurableRebuildRollbackPlan>;
export declare function hasDurableRebuildRollback(op: Pick<OperationRecord, "sourceRuntimeRecovery">): boolean;
export declare function assertDurableRebuildRollbackClaimable(tx: PlatformStateTransaction, op: Stored<OperationRecord>): Promise<void>;
export declare function readDurableRebuildRollback(store: PlatformStateStore, operationId: string, claimStartedAt: number): Promise<{
    receipt: DurableRebuildRollbackReceipt;
    input: DurableRebuildRequest;
    user: Stored<import("./platform-state/users.js").PlatformUserRecord>;
    source: Stored<GatewayRoot>;
    target: Stored<GatewayRoot>;
    sourceAssignment: Stored<import("@octogee/shared/types/gateway-releases").AssignmentDoc>;
    targetAssignment: Stored<import("@octogee/shared/types/gateway-releases").AssignmentDoc> | undefined;
    writers: {
        source: DurableRebuildVm;
        target: DurableRebuildVm;
    };
    disks: DurableRebuildDisks;
    op: Stored<OperationRecord>;
}>;
export declare function recordDurableRebuildRollbackSourceBoot(store: PlatformStateStore, operationId: string, claimStartedAt: number, observed: DurableRebuildVm & {
    status: "RUNNING";
    startedAt: number;
    internalIp: string;
    provisioningModel: "SPOT" | "STANDARD" | null;
}, now: number): Promise<void>;
export declare function advanceDurableRebuildRollback(store: PlatformStateStore, { operationId, claimStartedAt, observedPhase, now, targetExclusion }: {
    operationId: string;
    claimStartedAt: number;
    observedPhase: DurableRebuildRollbackPhase;
    now: number;
    targetExclusion?: DurableRebuildRollbackExclusion;
}): Promise<void>;
export declare function completedDurableRebuildRollback(op: OperationRecord, targetGatewayId: string, candidate: NonNullable<ReturnType<typeof readDurableRebuildCandidateHome>>): boolean;

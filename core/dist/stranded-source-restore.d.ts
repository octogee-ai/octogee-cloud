import { type ScheduleRestoreFailureRecord } from "@octogee/shared/types/fleet-controller";
import { type MigrationClient } from "./fleet-migration-client.js";
import type { NormalFleetMutationResult } from "./normal-fleet-mutation.js";
import type { PlatformStateStore } from "./platform-state/index.js";
export interface StrandedSource {
    uid: string;
    slug: string;
    gatewayId: string;
    epoch: number;
    assignmentUpdatedAt: number;
    operationId: string;
    attemptStartedAt: number;
    targetGatewayId: string;
}
export type ScheduleTransferRestored = boolean | "none";
export type SchedulesRestored = ScheduleTransferRestored | "unknown";
export type SourceIngress = "resumed" | "remounts-from-durable-state";
export interface StrandedSourceRestored {
    uid: string;
    slug: string;
    gatewayId: string;
    operationId: string;
    targetGatewayId: string;
    state: "serving";
    schedulesRestored: SchedulesRestored;
    sourceDraining: boolean;
    newMoveEpoch: number | null;
    sourceIngress: SourceIngress;
    endedPendingMove: boolean;
}
export type SourceHome = "present" | "absent" | "partial";
type GatewayUserCall = {
    operationId: string;
    gatewayId: string;
    slug: string;
};
type ScheduleCall = GatewayUserCall & {
    uid: string;
    attemptStartedAt: number;
};
export type ResumeSourceIngress = (input: GatewayUserCall) => Promise<void>;
declare const OUTCOME_UNKNOWN = "outcome-unknown";
export type ScheduleRestoreAnswer = ScheduleTransferRestored | typeof OUTCOME_UNKNOWN;
export type RestoreSourceSchedules = (input: ScheduleCall) => Promise<ScheduleRestoreAnswer>;
export type ReadSourceHome = (input: GatewayUserCall) => Promise<SourceHome>;
export type DiscardTargetCopy = (input: GatewayUserCall) => Promise<{
    wasMounted: boolean;
}>;
export interface StrandedSourceGatewayCalls {
    resumeSourceIngress: ResumeSourceIngress;
    restoreSourceSchedules: RestoreSourceSchedules;
    readSourceHome: ReadSourceHome;
    discardTargetCopy: DiscardTargetCopy;
    settleSchedulesWithoutHome: RestoreSourceSchedules;
}
export interface StrandedSourceRestoreDeps extends StrandedSourceGatewayCalls {
    store: PlatformStateStore;
    log: (message: string) => void;
    now?: () => Date;
}
export declare class StrandedSourceGatewayCallFailed extends Error {
    readonly gatewayId: string;
    readonly operationId: string;
    readonly gatewayAnswered: boolean;
    readonly code: "source-resume-failed" | "target-discard-failed";
    constructor(input: {
        gatewayId: string;
        operationId: string;
        code: StrandedSourceGatewayCallFailed["code"];
        message: string;
        cause: unknown;
    });
}
export declare class StrandedSourceResumeFailed extends StrandedSourceGatewayCallFailed {
    constructor(source: StrandedSource, cause: unknown);
}
export declare function readStrandedSource(store: PlatformStateStore, uid: string, now: number): Promise<StrandedSource>;
export declare function restoreStrandedSourceServing(deps: StrandedSourceRestoreDeps, expected: StrandedSource): Promise<StrandedSourceRestored>;
export declare function strandedSourceRestoreOutcome(restored: Pick<StrandedSourceRestored, "slug" | "gatewayId" | "schedulesRestored" | "sourceDraining" | "newMoveEpoch">): NormalFleetMutationResult;
export interface StrandedSourceGatewayDeps {
    store: PlatformStateStore;
    clientFor: (gatewayId: string) => Promise<MigrationClient>;
    migrationIdFor: (operationId: string) => string;
    log: (message: string) => void;
    now?: () => number;
}
export declare function strandedSourceGatewayCalls(deps: StrandedSourceGatewayDeps): StrandedSourceGatewayCalls;
export type ScheduleTransferStatus = "none" | "unresolved" | "restored";
declare const RETRY_FENCE_KIND = "schedule-restore-retry";
export interface ScheduleRestoreRetryFence {
    kind: typeof RETRY_FENCE_KIND;
    auditId: string;
    uid: string;
    gatewayId: string;
    failedMoveId: string;
    takenAt: number;
    outcome: "pending" | "unknown";
}
export interface ScheduleRecovery {
    uid: string;
    slug: string;
    gatewayId: string;
    epoch: number;
    failedMoveId: string;
    migrationId: string;
    attemptStartedAt: number;
    transfer: ScheduleTransferStatus;
    schedules: number;
    restoreAttemptedAt: number | null;
    restoreFailures: ScheduleRestoreFailureRecord[];
    retryFence: Pick<ScheduleRestoreRetryFence, "auditId" | "takenAt" | "outcome"> | null;
}
export interface ScheduleRestoreRetried {
    uid: string;
    slug: string;
    gatewayId: string;
    failedMoveId: string;
    schedulesRestored: ScheduleTransferRestored | "unknown";
    alreadyRestored: boolean;
    fence: "none" | "released" | "held-outcome-unknown";
}
export interface ScheduleRestoreRetryFenceReleased {
    uid: string;
    releasedAuditId: string;
    outcome: ScheduleRestoreRetryFence["outcome"];
    takenAt: number;
}
export interface ScheduleRestoreRetryDeps {
    store: PlatformStateStore;
    restoreSourceSchedules: RestoreSourceSchedules;
    log: (message: string) => void;
    now?: () => number;
}
export declare function readScheduleRecovery(store: PlatformStateStore, uid: string): Promise<ScheduleRecovery>;
export declare function readScheduleRestoreRetry(store: PlatformStateStore, uid: string): Promise<ScheduleRecovery>;
export declare function retryScheduleRestore(deps: ScheduleRestoreRetryDeps, expected: ScheduleRecovery, auditId: string): Promise<ScheduleRestoreRetried>;
export declare function scheduleRestoreRetryOutcome(retried: Pick<ScheduleRestoreRetried, "slug" | "gatewayId" | "failedMoveId" | "schedulesRestored" | "fence">): NormalFleetMutationResult;
export declare function readScheduleRestoreRetryFence(store: PlatformStateStore, uid: string, expectedAuditId: string): Promise<Pick<ScheduleRestoreRetryFence, "auditId" | "takenAt" | "outcome" | "gatewayId" | "failedMoveId">>;
export declare function releaseScheduleRestoreRetryFence(deps: {
    store: PlatformStateStore;
    log: (message: string) => void;
}, uid: string, expectedAuditId: string): Promise<ScheduleRestoreRetryFenceReleased>;
export {};

import type { FleetBrokerProjectCheckoutScope } from "@octogee/shared/types/fleet-broker";
import type { ScheduleRestoreFailureRecord, ScheduleTransferDoc } from "@octogee/shared/types/fleet-controller";
import type { WorkspaceMigrationPhase } from "@octogee/shared/types/workspace-migration";
import type { UserMigrationV2GatewayRootFence, UserMigrationV2Phase, UserMigrationV2State } from "@octogee/shared/types/glm";
import { type CleanWorkspaceAnchor, type MigrationClient } from "./fleet-migration-client.js";
export declare function isTargetSchedulerNotReady(error: unknown): boolean;
export declare function verifiedCleanWorkspaceAnchor(anchor: CleanWorkspaceAnchor | undefined): string | undefined;
type SchedulerRequest = Parameters<MigrationClient["scheduler"]>[0];
export declare function callReleasedTargetScheduler(deps: {
    client: MigrationClient;
    log: (msg: string) => void;
    now?: () => number;
    wait?: (delayMs: number) => Promise<void>;
}, request: SchedulerRequest): Promise<void>;
export type ScheduleRestoreRecord = Pick<ScheduleTransferDoc, "restoredTo" | "restoredAt"> & Required<Pick<ScheduleTransferDoc, "restoreAttemptedTo" | "restoreAttemptedAt" | "restoreFailures">>;
export interface ScheduleRestoreFailure {
    name: string;
    agentId: string | null;
    sourceJobId: string | null;
    error: string;
    transient: boolean;
}
interface ScheduleTransferScope {
    migrationId: string;
    slug: string;
}
export interface ScheduleRestoreDeps {
    client: MigrationClient;
    log: (msg: string) => void;
    now?: () => number;
    readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
    recordScheduleRestore: (migrationId: string, restore: ScheduleRestoreRecord) => Promise<void>;
}
export declare function scheduleRestoreRecord(gatewayId: string, at: number, failures: readonly ScheduleRestoreFailureRecord[], custodyReleased: boolean): ScheduleRestoreRecord;
export declare function awaitsOnlyCustodyRelease(doc: ScheduleTransferDoc): boolean;
export declare function restoreScheduleTransfer(deps: ScheduleRestoreDeps, input: ScheduleTransferScope & {
    gatewayId: string;
    doc?: ScheduleTransferDoc;
    custodyReleased?: boolean;
}): Promise<ScheduleRestoreFailure[]>;
export interface UserMigrationV2CutoverFence {
    operationId: string;
    migrationId: string;
    sourceGatewayId: string;
    sourceEpoch: number;
    sourceRelease: number;
    sourceAssignmentMode: "assigned" | "unassigned-live";
    sourceRootFence: UserMigrationV2GatewayRootFence;
    targetGatewayId: string;
    targetRelease: number;
    targetRootFence: UserMigrationV2GatewayRootFence;
}
export type UserMigrationV2ExecutionState = UserMigrationV2State & {
    cleanWorkspaceAnchorCommit?: string;
    cleanWorkspaceAnchorProjectCommits?: Record<string, string>;
};
export declare function userMigrationV2GatewayRootFence(value: unknown, gatewayId: string): UserMigrationV2GatewayRootFence | null;
export declare function userMigrationV2GatewayRootFenceEqual(left: UserMigrationV2GatewayRootFence | null | undefined, right: UserMigrationV2GatewayRootFence | null | undefined): boolean;
export declare function userMigrationV2GatewayRootFenceMatches(value: unknown, fence: UserMigrationV2GatewayRootFence): boolean;
export interface UserMigrationV2Deps {
    client: MigrationClient;
    setSourceAssignmentState: (state: "serving" | "quiescing") => Promise<void>;
    commitCutover: (fence: UserMigrationV2CutoverFence) => Promise<void>;
    now: () => number;
    log: (message: string) => void;
    wait?: (delayMs: number) => Promise<void>;
    setMigrationPhase?: (phase: WorkspaceMigrationPhase) => Promise<void>;
    readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
    saveScheduleTransfer: (transfer: ScheduleTransferDoc) => Promise<void>;
}
export declare function advanceUserMigrationV2(state: UserMigrationV2ExecutionState, deps: UserMigrationV2Deps): Promise<UserMigrationV2ExecutionState>;
export declare function isUserMigrationV2ForwardOnly(state: UserMigrationV2State): boolean;
export declare function isUserMigrationV2PostIntent(state: UserMigrationV2State): boolean;
export declare function isUserMigrationV2Transition(from: UserMigrationV2Phase, to: UserMigrationV2Phase): boolean;
export declare function beginUserMigrationV2Abort(state: UserMigrationV2State, reason: string, now: number): UserMigrationV2State;
export type UserMigrationV2ErrorClass = "retry" | "terminal";
export declare function classifyUserMigrationV2Error(error: unknown): UserMigrationV2ErrorClass;
export interface ReportedStep {
    name: string;
    status: "running" | "done" | "failed" | "skipped";
    error?: string;
}
export interface CutoverCommit {
    uid: string;
    slug: string;
    toGatewayId: string;
    fromGatewayId: string;
    flipMirror: boolean;
}
export type TargetSystemConfigConvergence = "source-commit" | "target-commit";
export interface UserMigrationV2RunDeps {
    client: MigrationClient;
    commitCutover: (commit: CutoverCommit) => Promise<void>;
    readCurrentGateway?: () => Promise<string | null>;
    prepareRollbackTarget?: (gatewayId: string, slug: string) => Promise<void>;
    prepareRollbackSource?: (gatewayId: string, slug: string) => Promise<void>;
    setAssignmentState?: (input: {
        gatewayId: string;
        uid: string;
        state: "serving" | "quiescing" | "migrating";
    }) => Promise<void>;
    readScheduleTransfer: (migrationId: string) => Promise<ScheduleTransferDoc | null>;
    saveScheduleTransfer: (doc: ScheduleTransferDoc) => Promise<void>;
    recordScheduleRestore: (migrationId: string, restore: ScheduleRestoreRecord) => Promise<void>;
    finishSchedulerHandoff?: () => Promise<void>;
    log: (msg: string) => void;
    reportStep?: (step: ReportedStep) => Promise<void> | void;
    setMigrationPhase?: (phase: WorkspaceMigrationPhase) => Promise<void>;
    readTargetSystemConfigCommit?: (gatewayId: string) => Promise<string | null>;
    persistForwardRecovery?: (state: {
        sourceSystemConfigCommit?: string;
    }) => Promise<void>;
    now?: () => number;
    wait?: (delayMs: number) => Promise<void>;
}
export interface UserMigrationV2RunInput {
    resumeForwardRecovery?: {
        sourceSystemConfigCommit?: string;
    };
    operationId?: string;
    migrationId: string;
    uid: string;
    slug: string;
    fromGatewayId: string;
    toGatewayId: string;
    crossGateway?: boolean;
    gateAssignment?: boolean;
    projectCheckoutScope?: FleetBrokerProjectCheckoutScope;
    includeActivationManifest?: boolean;
    preserveSource?: true;
    verifyPreparedTarget?: true;
    convergeTargetSystemConfig?: TargetSystemConfigConvergence;
}
export interface UserMigrationV2RunResult {
    waitingForUserIdle?: boolean;
    success: boolean;
    finalPhase: UserMigrationV2Phase;
    errorAt?: {
        phase: UserMigrationV2Phase;
        error: string;
    };
    rolledBack: boolean;
}
export declare function runUserMigrationV2(input: UserMigrationV2RunInput, deps: UserMigrationV2RunDeps): Promise<UserMigrationV2RunResult>;
export {};

export { builderHasActiveEnvironmentRollout } from "./environment-builder-rollout.js";
import type { NativeScheduleCheckpoint, RuntimeConfigRestoreOmission } from "@octogee/shared/types/fleet-controller";
export { durableRebuildAllowsSourceHome, durableRebuildCandidateRuntime, readDurableRebuildCandidateHome, readDurableRebuildHomeDisk, readDurableRebuildRetiredHome } from "./durable-rebuild-home.js";
import type { OperationRecord, PlatformStateStore } from "./platform-state/index.js";
export declare class DurableRebuildApprovalChangedError extends Error {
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
export declare function reserveDurableRebuild(store: PlatformStateStore, input: DurableRebuildRequest, excludedSource: DurableRebuildExcludedSource, now: number): Promise<DurableRebuildRestore>;

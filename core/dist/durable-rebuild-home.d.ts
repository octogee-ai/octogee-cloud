import type { RetainedUserHome } from "@octogee/shared/types/glm";
import type { FleetRegistryRecord, PlatformStateTransaction, PlatformUserRecord } from "./platform-state/index.js";
export declare function durableRebuildPreparationExpired(createdAt: number, now: number): boolean;
type TargetRelease = {
    release: number;
    openclawSourceSha: string;
    payloadHash: string;
};
export interface DurableRebuildCandidateScope {
    uid: string;
    sourceGatewayId: string;
    sourceAssignmentEpoch: number;
    targetRelease: TargetRelease;
}
export interface DurableRebuildCandidateHome extends DurableRebuildCandidateScope {
    phase: "preparing" | "promoted";
    home?: RetainedUserHome;
    instanceId?: string;
}
export declare function readDurableRebuildHomeDisk(value: unknown): RetainedUserHome | null;
export declare function readDurableRebuildCandidateHome(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): DurableRebuildCandidateHome | null;
export declare function durableRebuildCandidateRuntime(initial: FleetRegistryRecord, scope: DurableRebuildCandidateScope): FleetRegistryRecord;
export interface DurableRebuildHomePromotion {
    sourceHome: RetainedUserHome | null;
    targetHome: RetainedUserHome;
    sourceInstanceId?: string;
    sourcePodUid?: string;
    targetInstanceId: string;
}
type PromotionPlacement = {
    uid: string;
    fromGatewayId: string;
    gatewayId: string;
    operationId: string;
    assignmentEpoch: number;
};
export declare function durableRebuildAllowsSourceHome(user: PlatformUserRecord, sourceGatewayId: string): boolean;
export declare function promoteDurableRebuildHomeInTransaction(tx: PlatformStateTransaction, input: PromotionPlacement, scope: DurableRebuildHomePromotion): Promise<void>;
export declare function readDurableRebuildRetiredHome(runtime: Pick<FleetRegistryRecord, "vmHome"> | null | undefined): RetainedUserHome | null;
export {};

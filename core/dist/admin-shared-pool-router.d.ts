import type { Router } from "express";
import type { OperationStatus } from "@octogee/shared/types/glm";
import { type SharedPoolReplacement } from "@octogee/shared/types/shared-gateway-pool";
import type { AdminFleetMutationRunner } from "./admin-fleet-router.js";
import { type CentralReleaseAuthority } from "./artifact-registry.js";
import { type GatewayArtifact, type GatewayMutableConfig } from "./gateway-live-release.js";
import { type InstalledSharedReleaseReader, type GatewayKubernetesReader, type SourceRecoveryPendingReader } from "./fleet-state-sections.js";
import type { ProvisioningReadiness } from "./provisioning-sync.js";
import type { FleetRegistryRecord } from "./platform-state/fleet-registry.js";
import type { GatewayRoot } from "./platform-state/gateways.js";
import type { OperationRecord } from "./platform-state/operations.js";
import type { PlatformUserRecord } from "./platform-state/users.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "./platform-state/store.js";
export declare const SHARED_POOL_AUTOMATION_SOURCE = "shared-pool-scaler";
type SharedDrainPair = Pick<SharedPoolReplacement, "sourceGatewayId" | "targetGatewayId">;
type RepointableSharedDrain = SharedDrainPair & {
    sourceOpenClawSha: string;
};
type SharedDrainMoveProof = (transaction: PlatformStateTransaction, operation: Stored<OperationRecord>) => Promise<boolean>;
export interface AdminSharedPoolRouterDeps {
    store: PlatformStateStore;
    observeNativeReturnSharedDrains?: boolean;
    readInstalledSharedRelease?: InstalledSharedReleaseReader | undefined;
    releaseEnvironment?: "test" | "prod" | null;
    releaseAuthority?: CentralReleaseAuthority;
    platformArtifact?: GatewayArtifact;
    controllerStartedAt?: number | undefined;
    journal: AdminFleetMutationRunner;
    now?: () => number;
    provisioningReadiness?: ((uid: string) => ProvisioningReadiness | null) | undefined;
    readGatewayKubernetes?: GatewayKubernetesReader | undefined;
    sourceRecoveryPending?: SourceRecoveryPendingReader | undefined;
    proveSharedDrainMove?: SharedDrainMoveProof | undefined;
}
export declare function sharedSlotMutableConfig(): GatewayMutableConfig;
export interface FleetStateUser {
    readonly uid: string;
    readonly slug: string | null;
    readonly admitted: boolean;
    readonly accountLifecycle: PlatformUserRecord["accountLifecycle"];
    readonly provisioning: {
        readonly status?: string;
    };
    readonly gateway: {
        readonly gatewayId: string;
    } | null;
    readonly openclaw: {
        readonly managedBy?: "cowboy" | "operator";
    };
    readonly fences: Pick<PlatformUserRecord["fences"], "restoreFence" | "sourceTransferFence">;
    readonly homeArchiveUnderSnapshotCustody?: true;
    readonly provisioningReady?: ProvisioningReadiness | null;
}
export declare function readFleetState(store: PlatformStateStore, input: {
    operationStatuses: readonly OperationStatus[];
    observeNativeReturnSharedDrains?: boolean;
    proveSharedDrainMove?: SharedDrainMoveProof | undefined;
    readInstalledSharedRelease?: InstalledSharedReleaseReader | undefined;
    platformArtifact?: GatewayArtifact | undefined;
    controllerStartedAt?: number | undefined;
    now: number;
    provisioningReadiness?: ((uid: string) => ProvisioningReadiness | null) | undefined;
}): Promise<{
    platformArtifactHash: string | null;
    latestReleasePayloadHashes: {
        [k: string]: string | null;
    };
    platformCurrentSharedGatewayIds: string[];
    gatewayReleases: {
        [k: string]: import("./fleet-state-sections.js").GatewayReleaseSummary;
    };
    generatedAt: number;
    fleetControllerStartedAt: number | null;
    config: {
        sharedGatewayAutoscaling: import("@octogee/shared/types/shared-gateway-pool").SharedGatewayAutoscalingConfig | null;
        sizingProfiles: Readonly<Record<string, import("@octogee/shared/types/sizing-profile").GatewaySizingProfile>>;
        disposableGatewayIdleMs: number | null;
    };
    sharedPoolAutomation: Stored<import("./platform-state/controller-state.js").SharedPoolScalerState> | null;
    repointableSharedDrains?: RepointableSharedDrain[] | undefined;
    users: FleetStateUser[];
    gateways: readonly Stored<GatewayRoot>[];
    assignments: readonly Stored<import("@octogee/shared/types/gateway-releases").AssignmentDoc>[];
    runtimes: readonly Stored<FleetRegistryRecord>[];
    operations: readonly Stored<OperationRecord>[];
    heldNativeSharedDrains?: {
        operationId: string;
        oldGatewayId: string;
        replacementGatewayId: string;
        supersedableInboundOperationIds: string[];
    }[] | undefined;
}>;
export declare function addAdminSharedPoolRoutes(router: Router, deps: AdminSharedPoolRouterDeps): void;
export {};

import type { Router } from "express";
import type { AdminFleetMutationRunner } from "./admin-fleet-router.js";
import { type CentralReleaseAuthority } from "./artifact-registry.js";
import { type HomeCapabilitiesFactory, type IsolatedLifecycleDeps } from "./isolated-gateway-lifecycle/index.js";
import type { PlatformStateStore } from "./platform-state/store.js";
import type { UserAccountReader } from "./user-account.js";
import type { PodObservation } from "./isolated-gateway-lifecycle/index.js";
export interface AdminIsolatedCapabilities {
    namespace: string;
    sourceRecoveryPending: IsolatedLifecycleDeps["sourceRecoveryPending"];
    home?: HomeCapabilitiesFactory;
    readSizingKey?: IsolatedLifecycleDeps["readSizingKey"];
    ensureAuthSecret(input: {
        namespace: string;
        gatewayId: string;
    }): Promise<unknown>;
    readGatewayPodDiagnostics(gatewayId: string): Promise<PodObservation>;
    requestGatewayReconcile?: (gatewayId: string) => void;
}
export interface AdminPlacementIsolatedRouterDeps {
    releaseEnvironment?: "test" | "prod" | null;
    releaseAuthority?: CentralReleaseAuthority;
    store: PlatformStateStore;
    journal: AdminFleetMutationRunner;
    accounts: Pick<UserAccountReader, "get">;
    capabilities: AdminIsolatedCapabilities;
    log(message: string): void;
    warn(message: string): void;
    now?: () => number;
}
export declare function isolatedVerbRefusalBody(error: unknown): Record<string, unknown> | null;
export declare function addAdminPlacementIsolatedRoutes(router: Router, deps: AdminPlacementIsolatedRouterDeps): void;

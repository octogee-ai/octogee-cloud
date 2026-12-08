import type { PlatformStateTransaction } from "./platform-state/index.js";
export declare class EnvironmentBuilderRolloutConflictError extends Error {
}
export declare function builderHasDurableReleaseSelection(tx: PlatformStateTransaction, uid: string): Promise<boolean>;
export declare function builderHasActiveEnvironmentRollout(tx: PlatformStateTransaction, uid: string): Promise<boolean>;
export declare function builderHasPreparedRebuildDestination(tx: PlatformStateTransaction, uid: string, sourceGatewayId: string, now?: number): Promise<boolean>;

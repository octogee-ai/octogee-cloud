import type { Request } from "express";
import { type GatewayRuntimeDoc } from "@octogee/shared/types/gateway-releases";
import { type DurableGatewayRoot } from "../gateway-release-append.js";
import type { FleetRegistryRecord } from "../platform-state/fleet-registry.js";
import type { GatewayRoot } from "../platform-state/gateways.js";
import type { OperationRecord } from "../platform-state/operations.js";
import type { PlatformStateStore, PlatformStateTransaction, Stored } from "../platform-state/store.js";
export type ActorRequest = Request & {
    uid?: string;
    user?: {
        email?: string | null;
    };
};
export type GlmDoc = Record<string, unknown>;
export interface FirestoreDocLike {
    id: string;
    data(): GlmDoc;
}
export interface DurableGatewayRuntime {
    root: DurableGatewayRoot;
    runtime: GatewayRuntimeDoc | null;
    heartbeat: GlmDoc | null;
}
export declare function recordDoc(id: string, record: object): FirestoreDocLike;
export declare function runtimeRecordDoc(record: FleetRegistryRecord): FirestoreDocLike;
export declare function isPlainRecord(v: unknown): v is Record<string, unknown>;
export declare function exactRuntimeDoc(root: DurableGatewayRoot, data: unknown): GatewayRuntimeDoc | null;
export declare function durableRootOf(stored: GatewayRoot | null, gatewayId: string): DurableGatewayRoot | null;
export declare function readDurableGatewayRuntime(store: PlatformStateStore, gatewayId: string): Promise<DurableGatewayRuntime | null>;
export declare function readGatewayRegistrationReadiness(store: PlatformStateStore, gatewayId: string): Promise<{
    registered: boolean;
    status: string | null;
    gatewayClass: DurableGatewayRoot["gatewayClass"] | null;
}>;
export declare const ERR_GATEWAY_NOT_FOUND = "gateway not found";
export declare const ERR_USER_NOT_FOUND = "user not found";
export declare const ADMIN_FLEET_REQUEST_REASON = "Admin fleet request";
export declare const OP_KIND_MIGRATE_USER = "migrate-user";
interface NewOperationInput {
    kind: "add-gateway" | typeof OP_KIND_MIGRATE_USER | "retire-gateway" | "restart-gateway" | "rollout" | "deprovision-user" | "suspend-user" | "erase-user";
    createdBy: string;
    origin?: "automatic" | "operator";
    input: Record<string, unknown>;
}
export declare function asStringOrNull(v: unknown): string | null;
export declare function createOperation(store: PlatformStateStore, opts: NewOperationInput): Promise<string>;
export declare function inFlightOperationsForUid(transaction: Pick<PlatformStateTransaction, "journal">, uid: string): Promise<readonly Stored<OperationRecord>[]>;
export declare function operationDocs(operations: readonly {
    readonly id: string;
}[]): FirestoreDocLike[];
export declare const ROLLED_BACK_STATUS = "rolled-back";
export declare function coerceNumberOrNull(v: unknown): number | null;
export {};

import type { Router } from "express";
import { type AdminFleetMutationRunner, type FleetRouterDeps } from "../admin-fleet-router.js";
import type { OperationRecord } from "../platform-state/operations.js";
import type { PlatformStateStore, Stored } from "../platform-state/store.js";
export declare const OPERATION_LOOKUP_MAX_IDS = 200;
export declare function retryTransferTargetGatewayId(store: Pick<PlatformStateStore, "migrationTasks">, operation: Stored<OperationRecord>): Promise<string | undefined>;
export declare function shapeOperationsHistoryRecord(id: string, data: Record<string, unknown>): Record<string, unknown>;
export declare function addAdminParkedOperationRoutes(router: Router, deps: FleetRouterDeps, runAdminFleetMutation: AdminFleetMutationRunner): void;
export declare function addAdminOperationReadRoutes(router: Router, deps: FleetRouterDeps): void;

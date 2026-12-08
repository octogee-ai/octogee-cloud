import type { Router } from "express";
import type { AdminFleetMutationRunner, FleetRouterDeps } from "../admin-fleet-router.js";
import type { OperationRecord } from "../platform-state/operations.js";
export declare const ERR_TARGET_GATEWAY_NOT_READY = "target gateway not ready";
export declare function isInFlightUserMigration(operation: OperationRecord): boolean;
export declare function addAdminUserAssignmentRoutes(router: Router, deps: FleetRouterDeps, runAdminFleetMutation: AdminFleetMutationRunner): void;
export declare function addAdminUserMoveRoutes(router: Router, deps: FleetRouterDeps, runAdminFleetMutation: AdminFleetMutationRunner): void;

import type express from "express";
import { rateLimit } from "express-rate-limit";
import {
  createHoldSurgeOpenClawHandler,
  createResumeSurgeOpenClawHandler,
  createUnreserveSurgeOpenClawHandler,
  type SurgeOpenClawProcessHandlerDeps,
} from "../surge-openclaw-process-http.js";
import type { MigrationHandlerDeps } from "./shared.js";
import {
  createTargetImportHoldWitnessHandler,
  createPrepareImportHandler,
  createActivateImportHandler,
  createPrepareRsyncImportHandler,
  createFinishRsyncImportHandler,
  createAbortRsyncImportHandler,
} from "./target-import.js";
import {
  createQuiesceHandler,
  createFlushHandler,
  createExportPathsHandler,
  createSourceActivationReadinessHandler,
  createActivationManifestExportHandler,
  createPushRsyncStateHandler,
} from "./source-export.js";
import { createRestoreHandler, createHeldNativeSourceReconcileHandler } from "./restore.js";
import { createDurableConfigPreflightHandler } from "./durable-config-preflight.js";
import { createVerifyHandler } from "./verify.js";
import { createUnmountHandler } from "./unmount.js";
import { createCompleteSurgeHandoffHandler, createMigrationProgressHandler, createResumeHandler, createFreshTargetResumeHandler } from "./resume.js";
import {
  createSchedulerMigrationHandler,
  createScheduleTransferHandler,
  createSchedulerReadyHandler,
} from "./scheduler.js";

export { userDefaultAgentId, resolveOpenClawStateDir } from "./shared.js";
export type { SourceMountRefusal, MigrationHandlerDeps } from "./shared.js";
export { inspectCleanWorkspaceAnchor } from "./workspace-anchor.js";
export { readAgentSessions, readAgentSessionsAtPath } from "./agent-sessions.js";
export type { SessionsJson, AgentSessionEntry } from "./agent-sessions.js";
export { migrationImportBusy, ownsFinalMigrationImport } from "./import-sessions.js";
export { findPathTraversalViolation } from "./import-staging.js";
export {
  createQuiesceHandler,
  createFlushHandler,
  createExportPathsHandler,
  createSourceActivationReadinessHandler,
  createActivationManifestExportHandler,
  createPushRsyncStateHandler,
} from "./source-export.js";
export {
  createTargetImportHoldWitnessHandler,
  createPrepareImportHandler,
  createActivateImportHandler,
  createPrepareRsyncImportHandler,
  createFinishRsyncImportHandler,
  createAbortRsyncImportHandler,
} from "./target-import.js";
export { createRestoreHandler, createHeldNativeSourceReconcileHandler } from "./restore.js";
export { createVerifyHandler } from "./verify.js";
export { createUnmountHandler } from "./unmount.js";
export { createCompleteSurgeHandoffHandler, createMigrationProgressHandler, createResumeHandler, createFreshTargetResumeHandler } from "./resume.js";
export { createSchedulerMigrationHandler, createScheduleTransferHandler, createSchedulerReadyHandler } from "./scheduler.js";

// Every handler below proves a fleet-controller signature before it looks at the
// path's gatewayId (rejectMisaddressedGateway), so an unsigned caller cannot use
// the rejection to learn which gateway answers here.
export function registerMigrationRoutes(
  app: express.Express,
  migrationDeps: MigrationHandlerDeps,
  processControlDeps: SurgeOpenClawProcessHandlerDeps,
): void {
  const quota = rateLimit({ windowMs: 60_000, limit: 1200, standardHeaders: "draft-7", legacyHeaders: false });
  const restore = createRestoreHandler(migrationDeps);
  app.post("/restore/:gatewayId", quota, restore);
  app.post("/held-native-source-reconcile/:gatewayId", quota, createHeldNativeSourceReconcileHandler(migrationDeps));
  app.post("/resume-restore/:gatewayId", quota, restore);
  app.post("/durable-rebuild-preflight/:gatewayId", quota, createDurableConfigPreflightHandler(migrationDeps, processControlDeps.processGate));
  app.post("/target-import-hold/:gatewayId", quota, createTargetImportHoldWitnessHandler(migrationDeps));
  app.post("/migration-progress/:gatewayId", quota, createMigrationProgressHandler(migrationDeps));
  app.post("/resume/:gatewayId", quota, createResumeHandler(migrationDeps));
  app.post("/resume-fresh-target/:gatewayId", quota, createFreshTargetResumeHandler(migrationDeps));
  app.post("/scheduler/:gatewayId", quota, createSchedulerMigrationHandler(migrationDeps));
  app.post("/scheduler-ready/:gatewayId", quota, createSchedulerReadyHandler(migrationDeps));
  app.post("/schedules/:gatewayId", quota, createScheduleTransferHandler(migrationDeps));
  app.post("/quiesce/:gatewayId", quota, createQuiesceHandler(migrationDeps));
  app.post("/flush/:gatewayId", quota, createFlushHandler(migrationDeps));
  app.post("/verify/:gatewayId", quota, createVerifyHandler(migrationDeps));
  app.post("/export-paths/:gatewayId", quota, createExportPathsHandler(migrationDeps));
  app.post("/source-activation-ready/:gatewayId", quota, createSourceActivationReadinessHandler(migrationDeps));
  app.post(
    "/export-activation-manifest/:gatewayId", quota,
    createActivationManifestExportHandler(migrationDeps),
  );
  app.post("/prepare-import/:gatewayId", quota, createPrepareImportHandler(migrationDeps));
  app.post("/activate-import/:gatewayId", quota, createActivateImportHandler(migrationDeps));
  app.post("/prepare-rsync-import/:gatewayId", quota, createPrepareRsyncImportHandler(migrationDeps));
  app.post("/push-rsync-state/:gatewayId", quota, createPushRsyncStateHandler(migrationDeps));
  app.post("/finish-rsync-import/:gatewayId", quota, createFinishRsyncImportHandler(migrationDeps));
  app.post("/abort-rsync-import/:gatewayId", quota, createAbortRsyncImportHandler(migrationDeps));
  app.post(
    "/hold-surge-openclaw/:gatewayId", quota,
    createHoldSurgeOpenClawHandler(processControlDeps),
  );
  app.post(
    "/resume-surge-openclaw/:gatewayId", quota,
    createResumeSurgeOpenClawHandler(processControlDeps),
  );
  app.post(
    "/unreserve-surge-openclaw/:gatewayId", quota,
    createUnreserveSurgeOpenClawHandler(processControlDeps),
  );
  app.post("/complete-surge-handoff/:gatewayId", quota, createCompleteSurgeHandoffHandler(migrationDeps));
  app.post("/unmount/:gatewayId", quota, createUnmountHandler(migrationDeps));
}

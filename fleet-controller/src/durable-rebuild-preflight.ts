import { randomBytes } from "node:crypto";
import { collectChannelBindings } from "@octogee/core/broker-user-snapshot";
import { durableScheduleApprovalHash, durableWorkspaceApprovalHash } from "@octogee/core/durable-user-rebuild";
import { parseScheduleCheckpoint, parseWorkspaceCheckpoint, unsettledUserFences } from "@octogee/core/fleet-state";
import { requestDurableRebuildPreflight } from "@octogee/core/fleet-migration-client";
import type { FleetRegistryRecord, PlatformStateStore, PlatformUserRecord } from "@octogee/core/platform-state";
import { timestampMillis } from "@octogee/core/timestamps";
import { GATEWAY_UNREACHABLE_AFTER_MS } from "@octogee/shared/types/fleet-controller";
import { planDisklessScheduleRecovery } from "./lib/diskless-schedule-recovery.js";
import type { DurableRebuildCompatibility, DurableRebuildPreflightScope } from "./admin-durable-rebuild.js";

interface DurableRebuildPreflightDeps {
  store: PlatformStateStore;
  privateKey: string;
  resolveGatewayUrl(gatewayId: string): Promise<string>;
  log(message: string): void;
  now?: () => number;
  requestTarget?: typeof requestDurableRebuildPreflight;
}

function isRebuildPreflightOwner(user: PlatformUserRecord, fromGatewayId: string): boolean {
  return user.gateway?.gatewayId === fromGatewayId && unsettledUserFences(user.fences).length === 0;
}

function preflightSharedSourceMatches(source: FleetRegistryRecord, scope: DurableRebuildPreflightScope): boolean {
  return source.runtime === "cluster" && source.kubernetes?.pods?.length === 1 &&
    source.kubernetes.pods[0].uid === scope.sourcePodUid;
}

function acceptedSourceConfigCommit(source: FleetRegistryRecord, scope: DurableRebuildPreflightScope, now: number): string | null {
  const heartbeatAt = timestampMillis(source.heartbeat.lastHeartbeatAt);
  if (heartbeatAt == null || heartbeatAt > now || now - heartbeatAt > GATEWAY_UNREACHABLE_AFTER_MS) return null;
  const configStatus = source.heartbeat.configStatus as { state?: unknown; acceptedCommit?: unknown } | undefined;
  const shared = scope.sourcePodUid !== undefined;
  const commit = shared ? scope.sourceConfigRevision : configStatus?.acceptedCommit;
  const sourceCurrent = shared ? preflightSharedSourceMatches(source, scope) :
    source.vm?.instanceId === scope.sourceInstanceId && configStatus?.state === "clean";
  return sourceCurrent && typeof commit === "string" && /^[a-f0-9]{40,64}$/u.test(commit) ? commit : null;
}

function currentDurableCheckpoints(user: PlatformUserRecord, { fromGatewayId, expectedSourceEpoch }: DurableRebuildPreflightScope) {
  const { workspaceCheckpoint, scheduleCheckpoint } = user;
  if (!workspaceCheckpoint || !scheduleCheckpoint || ![workspaceCheckpoint, scheduleCheckpoint].every(checkpoint =>
    checkpoint.gatewayId === fromGatewayId && checkpoint.assignmentEpoch === expectedSourceEpoch)) return null;
  const workspace = parseWorkspaceCheckpoint(workspaceCheckpoint.commits);
  const scheduler = parseScheduleCheckpoint(scheduleCheckpoint.snapshot);
  return workspace && scheduler ? { workspace, scheduler } : null;
}

export function createDurableRebuildPreflightVerifier(deps: DurableRebuildPreflightDeps) {
  return async (scope: DurableRebuildPreflightScope): Promise<DurableRebuildCompatibility | null> => {
    const { uid, userSlug, fromGatewayId, toGatewayId, expectedSourceEpoch } = scope;

    const checkpoints = await deps.store.transaction({ label: "operator.rebuild.preflight-checkpoints", readOnly: true }, async tx => {
      const [user, source] = await Promise.all([tx.users.records.get(uid), tx.fleetRegistry.get(fromGatewayId)]);
      if (!user || !source || !isRebuildPreflightOwner(user, fromGatewayId)) return null;
      const commit = acceptedSourceConfigCommit(source, scope, (deps.now ?? Date.now)());
      if (!commit) return null;
      const durable = currentDurableCheckpoints(user, scope);
      if (!durable) return null;
      const { workspace, scheduler } = durable;
      const { bindings: channels } = await collectChannelBindings(tx, userSlug);
      const schedulePlan = planDisklessScheduleRecovery({
        snapshot: scheduler,
        migrationId: scheduler.operationId,
        requesterProfileId: null,
        owner: { slug: userSlug, channels, mattermostUserId: user.mattermostUserId },
        requireReauthorization: true,
      });
      const heldSchedules = new Map<string, string>();
      for (const job of schedulePlan.retained) {
        if (job.sourceJobId) heldSchedules.set(job.sourceJobId, job.error);
      }
      for (const id of scheduler.retainedJobIds ?? []) {
        if (!heldSchedules.has(id)) heldSchedules.set(id, "Saved in the source checkpoint for review.");
      }
      return { commit, workspace, scheduler, heldSchedules };
    });
    if (!checkpoints) return null;
    try {
      const response = await (deps.requestTarget ?? requestDurableRebuildPreflight)({
        migrationId: `mig-preflight-${randomBytes(16).toString("hex")}`,
        gatewayUrl: await deps.resolveGatewayUrl(toGatewayId),
        privateKey: deps.privateKey,
        gatewayId: toGatewayId,
        uid,
        slug: userSlug,
        expectedSystemConfigCommit: checkpoints.commit,
        targetOpenClawSourceSha: scope.targetRelease.openclawSourceSha,
        isolatedCandidate: { fromGatewayId, sourceAssignmentEpoch: expectedSourceEpoch,
          targetInstanceId: scope.targetInstanceId, targetRelease: scope.targetRelease },
      });
      return {
        configRevision: response.configRevision,
        workspaceCheckpoint: durableWorkspaceApprovalHash(checkpoints.workspace),
        scheduleCheckpoint: durableScheduleApprovalHash(checkpoints.scheduler),
        skippedSettings: response.skippedSettings,
        heldSchedules: [...checkpoints.heldSchedules].map(([id, reason]) => ({ id, reason })).sort((a, b) => a.id.localeCompare(b.id)),
      };
    } catch (error) {
      deps.log(`[durable-rebuild] target native preflight unavailable gateway=${toGatewayId}: ${error instanceof Error ? error.message : String(error)}`);
      return null;
    }
  };
}

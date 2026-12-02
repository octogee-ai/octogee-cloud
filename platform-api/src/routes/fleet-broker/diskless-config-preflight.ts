import type { Request, Response } from "express";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { workspaceGiteaOrg, systemConfigRepoName } from "@octogee/core/gitea-naming";
import { readDisklessSharedFreshPreflight, unsettledUserFences, type DisklessSharedRecoveryInput } from "@octogee/core/fleet-state";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { portableAgentPreferenceConfig } from "@octogee/shared/types/agent-import";
import { isValidUsername, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { readDurableRebuildCandidateHome } from "@octogee/core/durable-user-rebuild";
import { readGatewayArtifactInStore } from "@octogee/core/gateway-live-release";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import { FORBIDDEN, type GatewayBinding } from "./auth.js";

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

async function readAcknowledgedPreferences(slug: string, expectedCommit: string, agentIds: readonly string[], includeDefaults = false) {
  const org = workspaceGiteaOrg(slug);
  const repo = systemConfigRepoName();
  const readHead = async () => record(record(await giteaApi(org, `${repo}/branches/main`, "GET", undefined, AbortSignal.timeout(10_000))).commit).id;
  if (await readHead() !== expectedCommit) throw new Error("Gitea durable config revision changed");
  const config = record(await giteaApi(org, `${repo}/contents/openclaw.json?ref=${expectedCommit}`, "GET", undefined, AbortSignal.timeout(10_000)));
  if (config.type !== "file" || config.encoding !== "base64" || typeof config.content !== "string" || config.content.length > 2 * 1024 * 1024 ||
      await readHead() !== expectedCommit) throw new Error("Gitea durable config readback did not match its required revision");
  const value = JSON.parse(Buffer.from(config.content, "base64").toString("utf8")) as unknown;
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Gitea durable config is not an object");
  return portableAgentPreferenceConfig(value as Record<string, unknown>, agentIds, includeDefaults);
}

function preflightScope(body: unknown, gatewayId: string): DisklessSharedRecoveryInput | null {
  const request = record(body);
  const { uid, slug, migrationId, fromGatewayId, claimStartedAt } = request;
  const { release, payloadHash, openclawSourceSha } = record(request.targetRelease);
  if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") || typeof slug !== "string" || !isValidUsername(slug) ||
      typeof migrationId !== "string" || !/^mig-[A-Za-z0-9_-]{1,180}$/.test(migrationId) ||
      typeof fromGatewayId !== "string" || !fromGatewayId || !Number.isSafeInteger(claimStartedAt) ||
      typeof claimStartedAt !== "number" || !Number.isSafeInteger(release) || typeof release !== "number" ||
      typeof payloadHash !== "string" || !/^[a-f0-9]{64}$/.test(payloadHash) ||
      typeof openclawSourceSha !== "string" || !/^[a-f0-9]{40}$/.test(openclawSourceSha)) return null;
  return { uid, slug, migrationId, operationId: migrationId.slice(4), fromGatewayId, toGatewayId: gatewayId,
    claimStartedAt, targetRelease: { release, payloadHash, openclawSourceSha } };
}

export async function readBrokeredDisklessConfigPreflight(
  store: PlatformStateStore, bound: GatewayBinding, req: Request, res: Response,
): Promise<void> {
  const input = preflightScope(req.body.disklessConfigPreflight, bound.gatewayId);
  if (!input || !bound.podUid || bound.ownerUid !== undefined) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  try {
    const scope = await readDisklessSharedFreshPreflight({ store }, input);
    if (!scope || scope.targetPodUid !== bound.podUid || scope.configRevision !== req.body.disklessConfigPreflight.expectedSystemConfigCommit) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const projects = await collectStoredProjectAgentStates(store, input.uid, input.slug);
    const agentIds = [workspaceDefaultAgentId(input.slug), ...projects.map(project => projectAgentId(input.slug, project.projectId))];
    const desired = await readAcknowledgedPreferences(input.slug, scope.configRevision, agentIds);
    const observed = await readDisklessSharedFreshPreflight({ store }, input);
    if (observed?.targetPodUid !== scope.targetPodUid || observed.configRevision !== scope.configRevision) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ desired, agentIds, configRevision: scope.configRevision });
  } catch {
    res.status(409).json({ error: "diskless_config_preflight_unavailable" });
  }
}

export async function readBrokeredIsolatedConfigPreflight(
  store: PlatformStateStore, bound: GatewayBinding, req: Request, res: Response,
): Promise<void> {
  const input = record(req.body?.isolatedConfigPreflight);
  const { uid, slug, expectedSystemConfigCommit, fromGatewayId, sourceAssignmentEpoch, targetInstanceId } = input;
  const { release, openclawSourceSha, payloadHash } = record(input.targetRelease);
  const { gatewayId } = bound;
  if (typeof uid !== "string" || !uid || bound.ownerUid !== uid || !bound.podUid ||
      typeof slug !== "string" || !isValidUsername(slug) ||
      typeof expectedSystemConfigCommit !== "string" || !/^[a-f0-9]{40}$/.test(expectedSystemConfigCommit) ||
      typeof fromGatewayId !== "string" || !fromGatewayId || fromGatewayId === gatewayId ||
      !Number.isSafeInteger(sourceAssignmentEpoch) || typeof targetInstanceId !== "string" ||
      !/^\d+$/.test(targetInstanceId) || bound.podName !== gatewayVmPodName(gatewayId, targetInstanceId) ||
      typeof release !== "number" || !Number.isSafeInteger(release) || typeof openclawSourceSha !== "string" ||
      !/^[a-f0-9]{40}$/.test(openclawSourceSha) || typeof payloadHash !== "string" || !/^[a-f0-9]{64}$/.test(payloadHash)) {
    res.status(403).json(FORBIDDEN);
    return;
  }
  const authorized = () => store.transaction({ readOnly: true, label: "fleet-broker.isolated-preflight" }, async tx => {
    const [user, source, sourceAssignment, target, runtime, empty, artifact] = await Promise.all([
      tx.users.records.get(uid), tx.fleetRegistry.get(fromGatewayId), tx.gateways.assignments.get(fromGatewayId, uid),
      tx.gateways.roots.get(gatewayId), tx.fleetRegistry.get(gatewayId), tx.gateways.assignments.isEmpty(gatewayId),
      readGatewayArtifactInStore(tx, gatewayId, release),
    ]);
    const candidate = readDurableRebuildCandidateHome(runtime);
    const sourceConfig = record(source?.heartbeat.configStatus);
    return user?.slug === slug && user.gateway?.gatewayId === fromGatewayId && sourceAssignment?.slug === slug &&
      sourceAssignment?.state === "serving" && sourceAssignment.epoch === sourceAssignmentEpoch &&
      unsettledUserFences(user.fences).length === 0 &&
      (source?.runtime === "cluster" || (source?.runtime === "gce-vm" && sourceConfig.state === "clean" &&
        sourceConfig.acceptedCommit === expectedSystemConfigCommit)) &&
      target?.gatewayClass === "isolated" && target.ownerUid === uid && target.builderSlug === slug &&
      target.allocation?.claimedByUid === uid && empty && target.liveRelease === release &&
      target.desiredRelease === release && !target.runtimeRestartFence && !target.retirementClaim &&
      runtime?.runtime === "gce-vm" && runtime.vm?.instanceId === targetInstanceId && runtime.release === release &&
      runtime.heartbeat.openclawProcess?.state === "held" && runtime.heartbeat.openclawProcess.migrationId === null &&
      runtime.heartbeat.mountedCustomers.length === 0 &&
      candidate?.phase === "preparing" && candidate.uid === uid && candidate.instanceId === targetInstanceId &&
      candidate.sourceGatewayId === fromGatewayId && candidate.sourceAssignmentEpoch === sourceAssignmentEpoch &&
      candidate.targetRelease.release === release && candidate.targetRelease.openclawSourceSha === openclawSourceSha &&
      candidate.targetRelease.payloadHash === payloadHash && artifact?.openclawSourceSha === openclawSourceSha &&
      releasePayloadHash(artifact) === payloadHash;
  });
  try {
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    const projects = await collectStoredProjectAgentStates(store, uid, slug);
    const agentIds = [workspaceDefaultAgentId(slug), ...projects.map(project => projectAgentId(slug, project.projectId))];
    const desired = await readAcknowledgedPreferences(slug, expectedSystemConfigCommit, agentIds, true);
    if (!await authorized()) {
      res.status(403).json(FORBIDDEN);
      return;
    }
    res.json({ desired, agentIds, configRevision: expectedSystemConfigCommit });
  } catch {
    res.status(409).json({ error: "isolated_config_preflight_unavailable" });
  }
}

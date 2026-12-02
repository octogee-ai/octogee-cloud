import type { Request, Response } from "express";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { workspaceGiteaOrg, systemConfigRepoName } from "@octogee/core/gitea-naming";
import { readDisklessSharedFreshPreflight, type DisklessSharedRecoveryInput } from "@octogee/core/fleet-state";
import { collectStoredProjectAgentStates } from "@octogee/core/user-snapshot-mapping";
import type { PlatformStateStore } from "@octogee/core/platform-state";
import { portableAgentPreferenceConfig } from "@octogee/shared/types/agent-import";
import { isValidUsername, projectAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import { FORBIDDEN, type GatewayBinding } from "./auth.js";

function record(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

async function readAcknowledgedPreferences(slug: string, expectedCommit: string, agentIds: readonly string[]) {
  const org = workspaceGiteaOrg(slug);
  const repo = systemConfigRepoName();
  const readHead = async () => record(record(await giteaApi(org, `${repo}/branches/main`, "GET", undefined, AbortSignal.timeout(10_000))).commit).id;
  if (await readHead() !== expectedCommit) throw new Error("Gitea durable config revision changed");
  const config = record(await giteaApi(org, `${repo}/contents/openclaw.json?ref=${expectedCommit}`, "GET", undefined, AbortSignal.timeout(10_000)));
  if (config.type !== "file" || config.encoding !== "base64" || typeof config.content !== "string" || config.content.length > 2 * 1024 * 1024 ||
      await readHead() !== expectedCommit) throw new Error("Gitea durable config readback did not match its required revision");
  const value = JSON.parse(Buffer.from(config.content, "base64").toString("utf8")) as unknown;
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("Gitea durable config is not an object");
  return portableAgentPreferenceConfig(value as Record<string, unknown>, agentIds);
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

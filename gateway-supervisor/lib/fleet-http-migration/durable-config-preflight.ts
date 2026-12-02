import type { RequestHandler } from "express";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { log as provisionerLog, OPENCLAW_CONFIG, OPENCLAW_DIR, CUSTOMERS_DIR, AGENTS_DIR } from "@octogee/core/config";
import type { MigrationRequestBody } from "@octogee/shared/types/fleet-controller";
import { parseAgentId, workspaceDefaultAgentId, projectAgentId } from "@octogee/shared/types/identity";
import type { SurgeOpenClawProcessSupervisorClient } from "@octogee/shared/server/surge-openclaw-process";
import { withLogContext } from "@octogee/shared/server/service-logger";
import { readDurableConfigForProjection, readDurableSystemConfigHeadForSlug } from "../system-config.js";
import { assertHeldFreshConfig, assertNoLocalAgentStores } from "../fresh-runtime-stores.js";
import { readInstalledOpenClawBuild, PLATFORM_OPENCLAW_BINARY } from "../openclaw-installed-build.js";
import { previewBrokerNativeProjectionFromSnapshot } from "../user-lifecycle-broker-adapter.js";
import { materializePrivateConfigCandidate, projectDurableConfig, validatePrivateConfigCandidate } from "../durable-config-projection.js";
import { createFleetBrokerClient } from "../fleet-broker-client.js";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { gatewayScopedJobId } from "../fleet-signature.js";
import { type MigrationHandlerDeps, isRecord, parseAndVerifyJsonBody, resolveOpenClawStateDir } from "./shared.js";

interface DurableConfigPreflightRequest extends MigrationRequestBody {
  uid: string;
  gatewayId: string;
  expectedSystemConfigCommit: string;
  targetOpenClawSourceSha: string;
  disklessShared?: { fromGatewayId: string; claimStartedAt: number; targetRelease: {
    release: number; openclawSourceSha: string; payloadHash: string;
  } };
}

async function preflightDisklessShared(deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest) {
  const { migrationId, uid, slug, expectedSystemConfigCommit, targetOpenClawSourceSha, disklessShared } = body;
  if (!disklessShared || deps.adapter.isIsolatedGateway?.() !== false || disklessShared.targetRelease?.openclawSourceSha !== targetOpenClawSourceSha ||
      deps.getMountedUsers?.().includes(slug) !== false) {
    throw new Error("Diskless Shared preflight has no unmounted target");
  }
  const broker = createFleetBrokerClient(deps.gatewayId);
  const input = { ...disklessShared, migrationId, uid, slug, expectedSystemConfigCommit };
  const prepare = async () => {
    if (await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha) {
      throw new Error("Diskless Shared target OpenClaw source changed");
    }
    const authority = await broker.disklessConfigPreflight(input);
    if (authority.configRevision !== expectedSystemConfigCommit || !isRecord(authority.desired) ||
        !Array.isArray(authority.agentIds) || !authority.agentIds.includes(workspaceDefaultAgentId(slug))) {
      throw new Error("Diskless Shared preflight has no exact owner config revision");
    }
    return authority;
  };
  const authority = await prepare();
  const stateDir = resolveOpenClawStateDir();
  await assertNoLocalAgentStores(stateDir, authority.agentIds);
  const contents = await fs.readFile(OPENCLAW_CONFIG, "utf8");
  const baseline: unknown = JSON.parse(contents);
  if (!isRecord(baseline) || !isRecord(baseline.agents) ||
      authority.agentIds.some(id => agentIdsFromConfig(baseline).includes(id))) {
    throw new Error("Diskless Shared target has an incomplete baseline or retained runtime roster");
  }
  const additions = Object.fromEntries(authority.agentIds.map(id => {
    const agent = parseAgentId(id);
    if (agent.kind === "unknown" || agent.username !== slug) throw new Error("Diskless Shared preflight has a foreign agent");
    const workspace = path.join(CUSTOMERS_DIR, slug, ...(agent.kind === "project" ? ["projects", agent.project] : []));
    return [id, { workspace, agentDir: path.join(AGENTS_DIR, id, "agent") }];
  }));
  if (isRecord(baseline.agents.entries)) Object.assign(baseline.agents.entries, additions);
  else if (Array.isArray(baseline.agents.list)) baseline.agents.list.push(...Object.entries(additions).map(([id, entry]) => ({ id, ...entry })));
  else throw new Error("Diskless Shared target has no explicit agent roster");
  const result = await projectDurableConfig(authority.desired, baseline, authority.agentIds,
    config => validatePrivateConfigCandidate(OPENCLAW_DIR, config), false);
  const observed = await prepare();
  if (deps.getMountedUsers?.().includes(slug) !== false ||
      JSON.stringify(observed) !== JSON.stringify(authority) || await fs.readFile(OPENCLAW_CONFIG, "utf8") !== contents) {
    throw new Error("Diskless Shared target preflight inputs changed");
  }
  await assertNoLocalAgentStores(stateDir, authority.agentIds);
  return { configRevision: expectedSystemConfigCommit, skippedSettings: result.skipped };
}

export function createDurableConfigPreflightHandler(
  deps: MigrationHandlerDeps, processGate?: Partial<Pick<SurgeOpenClawProcessSupervisorClient, "status">>,
): RequestHandler {
  return (req, res) => withLogContext({}, async () => {
    const log = deps.log ?? provisionerLog;
    const body = parseAndVerifyJsonBody<DurableConfigPreflightRequest>(req, res, deps, log,
      (migrationId, gatewayId) => gatewayScopedJobId(`durable-rebuild-preflight/${migrationId}`, gatewayId));
    if (!body) return;
    const { slug, uid, migrationId, expectedSystemConfigCommit, targetOpenClawSourceSha } = body;
    if (typeof uid !== "string" || !uid || uid.length > 128 || uid.includes("/") ||
        body.gatewayId !== deps.gatewayId || typeof expectedSystemConfigCommit !== "string" || !/^[a-f0-9]{40,64}$/.test(expectedSystemConfigCommit) ||
        typeof targetOpenClawSourceSha !== "string" || !/^[a-f0-9]{40}$/.test(targetOpenClawSourceSha)) {
      res.status(400).json({ error: "invalid_durable_config_preflight" });
      return;
    }
    const targetPodUid = process.env.POD_UID?.trim();
    const assertHeldTarget = async () => {
      if (!targetPodUid || deps.adapter.isIsolatedGateway?.() !== true || deps.adapter.isConfiguredUser?.(slug) !== true) {
        throw new Error("Expected isolated destination is unavailable");
      }
      const stage = await processGate?.status?.();
      if (!stage || stage.podUid !== targetPodUid || stage.phase !== "held" || stage.mode !== "held" ||
          (stage.role !== "normal" && !(stage.role === "target" && stage.migrationId === migrationId &&
            stage.slug === slug && stage.targetPodUid === targetPodUid && !stage.completionStarted))) {
        throw new Error("Expected held destination is unavailable");
      }
      return stage;
    };
    try {
      if (body.disklessShared !== undefined) {
        res.json(await preflightDisklessShared(deps, body));
        return;
      }
      const held = await assertHeldTarget();
      await assertHeldFreshConfig();
      if (await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha) {
        throw new Error("Destination OpenClaw source changed");
      }
      const snapshot = await deps.readHeldSourceSnapshot?.(uid);
      if (snapshot?.uid !== uid || snapshot.slug !== slug) throw new Error("Destination cannot read the exact owner snapshot");
      const managed = previewBrokerNativeProjectionFromSnapshot(snapshot);
      const desired = readDurableConfigForProjection(slug, expectedSystemConfigCommit, OPENCLAW_DIR, { requireLocal: true });
      const contents = await fs.readFile(OPENCLAW_CONFIG, "utf8");
      const baseline: unknown = JSON.parse(contents);
      if (!isRecord(baseline)) throw new Error("Destination config baseline is unavailable");
      const agentIds = [workspaceDefaultAgentId(slug), ...(snapshot.projectAgents ?? []).map(agent => projectAgentId(slug, agent.projectId))];
      await assertNoLocalAgentStores(resolveOpenClawStateDir(), agentIds);
      const candidate = await materializePrivateConfigCandidate(OPENCLAW_DIR, baseline, managed(baseline));
      const result = await projectDurableConfig(desired, candidate, agentIds,
        config => validatePrivateConfigCandidate(OPENCLAW_DIR, config));
      const stillHeld = await assertHeldTarget();
      if (stillHeld.role !== held.role || stillHeld.migrationId !== held.migrationId ||
          await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha ||
          readDurableSystemConfigHeadForSlug(slug) !== expectedSystemConfigCommit ||
          await fs.readFile(OPENCLAW_CONFIG, "utf8") !== contents) {
        throw new Error("Preflight config inputs changed");
      }
      await assertNoLocalAgentStores(resolveOpenClawStateDir(), agentIds);
      res.json({ configRevision: expectedSystemConfigCommit, skippedSettings: result.skipped });
    } catch (error) {
      log(`[durable-config-preflight] ${slug}: held target preflight failed (${error instanceof Error ? error.name : "unknown"})`, { status: "failed" });
      res.status(409).json({ error: "durable_config_preflight_unavailable" });
    }
  });
}

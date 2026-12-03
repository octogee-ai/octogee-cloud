import type { Request, Response } from "express";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { log as provisionerLog, OPENCLAW_CONFIG, OPENCLAW_DIR, CUSTOMERS_DIR, AGENTS_DIR } from "@octogee/core/config";
import type { MigrationRequestBody } from "@octogee/shared/types/fleet-controller";
import { isValidUsername, parseAgentId, workspaceDefaultAgentId } from "@octogee/shared/types/identity";
import type { SurgeOpenClawProcessSupervisorClient } from "@octogee/shared/server/surge-openclaw-process";
import { withLogContext } from "@octogee/shared/server/service-logger";
import { gatewayVmPodName } from "@octogee/shared/types/glm";
import type { IsolatedConfigPreflightScope } from "@octogee/shared/types/fleet-broker";
import { assertHeldFreshConfig, assertNoLocalAgentStores, assertSharedDurableUnmountReceiptAvailable, assertSharedFreshRuntimeEligibility, SharedRuntimeAlreadyReleasedError } from "../fresh-runtime-stores.js";
import { runOpenClaw } from "../openclaw-cli.js";
import { readInstalledOpenClawBuild, PLATFORM_OPENCLAW_BINARY } from "../openclaw-installed-build.js";
import { buildMattermostAccounts } from "../openclaw-config-users.js";
import { projectDurableConfig, validatePrivateConfigCandidate } from "../durable-config-projection.js";
import { createFleetBrokerClient } from "../fleet-broker-client.js";
import { agentIdsFromConfig } from "@octogee/core/byosub-restore";
import { gatewayScopedJobId } from "../fleet-signature.js";
import { type MigrationHandlerDeps, isRecord, parseAndVerifyJsonBody, resolveOpenClawStateDir } from "./shared.js";

interface DurableConfigPreflightRequest extends MigrationRequestBody {
  uid: string;
  gatewayId: string;
  expectedSystemConfigCommit: string;
  targetOpenClawSourceSha: string;
  isolatedCandidate?: IsolatedConfigPreflightScope;
  plannedShared?: NonNullable<DurableConfigPreflightRequest["disklessShared"]> & { targetPodUid: string };
  sharedEligibility?: { targetPodUid: string };
  sharedSource?: { sourcePodUid: string; sourceOpenClawSourceSha: string };
  disklessShared?: { fromGatewayId: string; claimStartedAt: number; targetRelease: {
    release: number; openclawSourceSha: string; payloadHash: string;
  } };
}

function addTargetRoster(baseline: Record<string, unknown>, slug: string, agentIds: readonly string[]) {
  if (!isRecord(baseline.agents) || new Set(agentIds).size !== agentIds.length) {
    throw new Error("Durable preflight target has no valid agent roster");
  }
  const additions = Object.fromEntries(agentIds.map(id => {
    const agent = parseAgentId(id);
    if (agent.kind === "unknown" || agent.username !== slug) throw new Error("Durable preflight has a foreign agent");
    const workspace = path.join(CUSTOMERS_DIR, slug, ...(agent.kind === "project" ? ["projects", agent.project] : []));
    return [id, { workspace, agentDir: path.join(AGENTS_DIR, id, "agent") }];
  }));
  if (isRecord(baseline.agents.entries)) Object.assign(baseline.agents.entries, additions);
  else if (Array.isArray(baseline.agents.list)) baseline.agents.list.push(...Object.entries(additions).map(([id, entry]) => ({ id, ...entry })));
  else throw new Error("Durable preflight target has no explicit agent roster");
}

function addHeldMattermostBaseline(baseline: Record<string, unknown>, slug: string, agentIds: readonly string[]) {
  const channels = isRecord(baseline.channels) ? baseline.channels : {};
  const mattermost = isRecord(channels.mattermost) ? channels.mattermost : {};
  const placeholderId = "a".repeat(26);
  const coach = buildMattermostAccounts([
    { uid: slug, slug, customerMmUserId: placeholderId, channels: [], agentProjects: new Set() },
  ], new Map([[slug, "preflight"]]))[`${slug}-coach`];
  if (!coach) throw new Error("Held preflight Mattermost baseline could not be built");
  const { groups: _removeGroups, ...account } = coach;
  const accounts = isRecord(mattermost.accounts) ? mattermost.accounts : {};
  for (const agentId of agentIds) {
    const agent = parseAgentId(agentId);
    const accountId = agent.kind === "project" ? `${slug}-proj-${agent.project}` : `${slug}-coach`;
    accounts[accountId] = { ...account, baseUrl: "http://127.0.0.1:1", enabled: false, botToken: "octogee-private-native-validation-placeholder" };
  }
  baseline.channels = { ...channels, mattermost: { ...mattermost, enabled: false, accounts } };
}

async function attestSharedDurableSource(deps: MigrationHandlerDeps, slug: string,
  { sourcePodUid, sourceOpenClawSourceSha }: NonNullable<DurableConfigPreflightRequest["sharedSource"]>) {
  if (!sourcePodUid || process.env.POD_UID !== sourcePodUid || deps.adapter.isIsolatedGateway?.() !== false ||
      !deps.adapter.removeImportedUserBySlug || deps.getMountedUsers?.().includes(slug) !== true ||
      await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== sourceOpenClawSourceSha) {
    throw new Error("Shared durable exclusion receipt preflight lost its exact mounted source");
  }
  await assertSharedDurableUnmountReceiptAvailable(resolveOpenClawStateDir());
  return { sourcePodUid, sourceOpenClawSourceSha, durableExclusionReceipts: true };
}

async function verifyFreshSharedTarget(deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest, targetPodUid: string) {
  const { slug, targetOpenClawSourceSha } = body;
  if (!targetPodUid || process.env.POD_UID !== targetPodUid || deps.adapter.isIsolatedGateway?.() !== false ||
      deps.getMountedUsers?.().includes(slug) !== false ||
      await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha) {
    throw new Error("Shared fresh runtime eligibility lost its exact target pod");
  }
  const stateDir = resolveOpenClawStateDir();
  await assertSharedFreshRuntimeEligibility(stateDir, targetPodUid, slug);
  const current: unknown = JSON.parse(await fs.readFile(OPENCLAW_CONFIG, "utf8"));
  if (!isRecord(current) || !isRecord(current.agents) || agentIdsFromConfig(current).some(id => {
    const agent = parseAgentId(id);
    return agent.kind !== "unknown" && agent.username === slug;
  })) throw new Error("Shared fresh runtime eligibility found the tenant in the target roster");
  return { targetPodUid, targetOpenClawSourceSha, eligible: true };
}

function requireUnassignedSharedScope(deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest) {
  const { slug, targetOpenClawSourceSha, disklessShared, plannedShared } = body;
  const scope = plannedShared ?? disklessShared;
  if (!scope || ![deps.adapter.isIsolatedGateway?.() === false, scope.targetRelease?.openclawSourceSha === targetOpenClawSourceSha,
    deps.getMountedUsers?.().includes(slug) === false].every(Boolean)) {
    throw new Error("Shared preflight has no unmounted target");
  }
  return scope;
}

async function preflightShared(deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest) {
  const { migrationId, uid, slug, expectedSystemConfigCommit, targetOpenClawSourceSha, plannedShared } = body;
  const scope = requireUnassignedSharedScope(deps, body);
  if (plannedShared) await verifyFreshSharedTarget(deps, body, plannedShared.targetPodUid);
  const broker = createFleetBrokerClient(deps.gatewayId);
  const input = { fromGatewayId: scope.fromGatewayId, claimStartedAt: scope.claimStartedAt, targetRelease: scope.targetRelease,
    migrationId, uid, slug, expectedSystemConfigCommit };
  const prepare = async () => {
    if (await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha) {
      throw new Error("Shared target OpenClaw source changed");
    }
    const authority = await (plannedShared ? broker.plannedSharedConfigPreflight(input) : broker.disklessConfigPreflight(input));
    if (authority.configRevision !== expectedSystemConfigCommit || !isRecord(authority.desired) ||
        !Array.isArray(authority.agentIds) || !authority.agentIds.includes(workspaceDefaultAgentId(slug))) {
      throw new Error("Shared preflight has no exact owner config revision");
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
    throw new Error("Shared target has an incomplete baseline or retained runtime roster");
  }
  addTargetRoster(baseline, slug, authority.agentIds);
  const result = await projectDurableConfig(authority.desired, baseline, authority.agentIds,
    config => validatePrivateConfigCandidate(OPENCLAW_DIR, config), false);
  const observed = await prepare();
  if (deps.getMountedUsers?.().includes(slug) !== false ||
      JSON.stringify(observed) !== JSON.stringify(authority) || await fs.readFile(OPENCLAW_CONFIG, "utf8") !== contents) {
    throw new Error("Shared target preflight inputs changed");
  }
  await assertNoLocalAgentStores(stateDir, authority.agentIds);
  if (plannedShared) await verifyFreshSharedTarget(deps, body, plannedShared.targetPodUid);
  return { configRevision: expectedSystemConfigCommit, skippedSettings: result.skipped };
}

type ProcessStatus = Partial<Pick<SurgeOpenClawProcessSupervisorClient, "status">>;

async function readHeldCandidate(
  deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest, processGate: ProcessStatus | undefined, targetPodUid: string | undefined,
) {
  if (!targetPodUid || deps.adapter.isIsolatedGateway?.() !== true || deps.adapter.isConfiguredUser?.(body.slug) !== true) {
    throw new Error("Expected isolated destination is unavailable");
  }
  const stage = await processGate?.status?.();
  if (stage?.podUid !== targetPodUid || stage.phase !== "held" || stage.mode !== "held" || stage.role !== "normal") {
    throw new Error("Expected held destination is unavailable");
  }
  return stage;
}

async function preflightIsolatedCandidate(
  deps: MigrationHandlerDeps, body: DurableConfigPreflightRequest, processGate?: ProcessStatus,
) {
  const { uid, slug, expectedSystemConfigCommit, targetOpenClawSourceSha } = body;
  const targetPodUid = process.env.POD_UID?.trim();
  const candidate = body.isolatedCandidate;
  if (!candidate || candidate.targetRelease?.openclawSourceSha !== targetOpenClawSourceSha ||
      typeof candidate.targetInstanceId !== "string" ||
      !/^\d+$/.test(candidate.targetInstanceId) || gatewayVmPodName(deps.gatewayId, candidate.targetInstanceId) !== targetPodUid) throw new Error("Isolated candidate scope is unavailable");
  const held = await readHeldCandidate(deps, body, processGate, targetPodUid);
  await assertHeldFreshConfig();
  const broker = createFleetBrokerClient(deps.gatewayId);
  const prepare = async () => {
    if (await readInstalledOpenClawBuild(PLATFORM_OPENCLAW_BINARY) !== targetOpenClawSourceSha) {
      throw new Error("Destination OpenClaw source changed");
    }
    const authority = await broker.isolatedConfigPreflight({ ...candidate, uid, slug, expectedSystemConfigCommit });
    if (authority.configRevision !== expectedSystemConfigCommit || !isRecord(authority.desired) ||
        !Array.isArray(authority.agentIds) || !authority.agentIds.includes(workspaceDefaultAgentId(slug))) {
      throw new Error("Isolated candidate has no exact owner config revision");
    }
    return authority;
  };
  const authority = await prepare();
  const stateDir = resolveOpenClawStateDir();
  await assertNoLocalAgentStores(stateDir, authority.agentIds);
  const contents = await fs.readFile(OPENCLAW_CONFIG, "utf8");
  const baseline: unknown = JSON.parse(contents);
  if (!isRecord(baseline)) throw new Error("Destination config baseline is unavailable");
  addTargetRoster(baseline, slug, authority.agentIds);
  addHeldMattermostBaseline(baseline, slug, authority.agentIds);
  const result = await projectDurableConfig(authority.desired, baseline, authority.agentIds,
    config => validatePrivateConfigCandidate(OPENCLAW_DIR, config, (args, options) => runOpenClaw(args, {
      ...options,
      env: { ...options.env, OPENCLAW_AGENT_STORE_DSN: "postgresql://preflight:preflight@127.0.0.1:1/preflight" },
    })));
  const stillHeld = await readHeldCandidate(deps, body, processGate, targetPodUid);
  const observed = await prepare();
  if (stillHeld.role !== held.role || stillHeld.migrationId !== held.migrationId ||
      JSON.stringify(observed) !== JSON.stringify(authority) || await fs.readFile(OPENCLAW_CONFIG, "utf8") !== contents) {
    throw new Error("Preflight config inputs changed");
  }
  await assertHeldFreshConfig();
  await assertNoLocalAgentStores(stateDir, authority.agentIds);
  return { configRevision: expectedSystemConfigCommit, skippedSettings: result.skipped };
}

function validPreflightRequest(body: DurableConfigPreflightRequest, gatewayId: string): boolean {
  const { uid, expectedSystemConfigCommit, targetOpenClawSourceSha } = body;
  const requiresConfig = body.sharedEligibility === undefined && body.sharedSource === undefined;
  const artifact = body.sharedSource === undefined ? targetOpenClawSourceSha : body.sharedSource?.sourceOpenClawSourceSha;
  const config = typeof expectedSystemConfigCommit === "string" && /^[a-f0-9]{40,64}$/.test(expectedSystemConfigCommit);
  const validUid = typeof uid === "string" && uid.length > 0 && uid.length <= 128 && !uid.includes("/");
  return [validUid, isValidUsername(body.slug), body.gatewayId === gatewayId, !requiresConfig || config,
    typeof artifact === "string" && /^[a-f0-9]{40}$/.test(artifact)].every(Boolean);
}

export function createDurableConfigPreflightHandler(deps: MigrationHandlerDeps, processGate?: ProcessStatus) {
  return (req: Request, res: Response) => withLogContext({}, async () => {
    const log = deps.log ?? provisionerLog;
    const body = parseAndVerifyJsonBody<DurableConfigPreflightRequest>(req, res, deps, log,
      (migrationId, gatewayId) => gatewayScopedJobId(`durable-rebuild-preflight/${migrationId}`, gatewayId));
    if (!body) return;
    const { slug } = body;
    if (!validPreflightRequest(body, deps.gatewayId)) {
      res.status(400).json({ error: "invalid_durable_config_preflight" });
      return;
    }
    try {
      const shared = [body.disklessShared, body.plannedShared].filter(scope => scope !== undefined);
      if ([body.disklessShared, body.plannedShared, body.isolatedCandidate, body.sharedEligibility, body.sharedSource].filter(scope => scope !== undefined).length > 1) {
        throw new Error("Conflicting preflight scopes");
      }
      if (body.sharedSource) {
        res.json(await attestSharedDurableSource(deps, slug, body.sharedSource));
        return;
      }
      if (body.sharedEligibility) {
        res.json(await verifyFreshSharedTarget(deps, body, body.sharedEligibility.targetPodUid));
        return;
      }
      const report = shared.length === 0
        ? await preflightIsolatedCandidate(deps, body, processGate)
        : await preflightShared(deps, body);
      res.json(report);
    } catch (error) {
      log(`[durable-config-preflight] ${slug}: preflight failed (${error instanceof Error ? error.name : "unknown"})`, { status: "failed" });
      const code = body.sharedEligibility && error instanceof SharedRuntimeAlreadyReleasedError
        ? "shared_runtime_reentry_unavailable" : "durable_config_preflight_unavailable";
      res.status(409).json({ error: code });
    }
  });
}

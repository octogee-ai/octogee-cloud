import { isDeepStrictEqual } from "node:util";
import * as fs from "node:fs/promises";
import * as os from "node:os";
import * as path from "node:path";
import type { MigrationRequestBody, PushRsyncStateRequestBody } from "@octogee/shared/types/fleet-controller";
import type { FleetBrokerAgentAnchor } from "@octogee/shared/types/fleet-broker";
import { parseAgentId } from "@octogee/shared/types/identity";
import { planPostgresAgentExport, type PostgresAgentExport } from "../agent-store-snapshot.js";
import {
  writeActivationManifest,
  assertSourceIdentityCustody,
  captureSourceWorkspaceIdentities,
  readActivationManifest,
} from "../migration-activation-manifest.js";
import { OPENCLAW_DIR } from "../config.js";
import { userFileStatePaths } from "../user-file-state.js";
import {
  assertConfiguredUserPortableStatePlanOnDisk,
  configuredUserPortableStatePlanFromConfig,
  type ConfiguredUserPortableStatePlan,
} from "../local-default-agent-wired.js";
import { isSafeDefaultAgentPortableStatePath } from "../openclaw-config-users.js";
import { type MigrationHandlerDeps, resolveOpenClawStateDir, USER_SYSTEM_CONFIG_TRANSFER } from "./shared.js";

export function authorityBelongsToUser(authority: readonly FleetBrokerAgentAnchor[], slug: string): boolean {
  return new Set(authority.map(anchor => anchor.agentId)).size === authority.length &&
    authority.every(anchor => { const parsed = parseAgentId(anchor.agentId); return parsed.kind !== "unknown" && parsed.username === slug; });
}

export async function authorizedAgentSources(stateDir: string, authority: readonly FleetBrokerAgentAnchor[], carried: readonly { cwd: string; path: string }[]) {
  const sources = [];
  for (const anchor of authority) {
    const relative = path.join("agents", anchor.agentId);
    if (carried.some(item => item.cwd === stateDir && (item.path === relative || item.path.startsWith(relative + path.sep)))) continue;
    const file = path.join(stateDir, relative);
    const stat = await fs.lstat(file).catch((error: NodeJS.ErrnoException) => {
      if (error.code === "ENOENT") return null;
      throw error;
    });
    if (!stat) continue;
    if (!stat.isDirectory() || await fs.realpath(file) !== file) throw new Error(`Carried agent directory is not canonical: ${anchor.agentId}`);
    sources.push({ cwd: stateDir, path: relative });
  }
  return sources;
}

async function retainedSourcePaths(plan: ConfiguredUserPortableStatePlan, stateDir: string, slug: string, authority: FleetBrokerAgentAnchor[]) {
  const sources = [];
  for (const item of plan.paths.filter(item => !isSafeDefaultAgentPortableStatePath(item.relativePath))) {
    const file = path.join(stateDir, item.relativePath);
    try { await fs.lstat(file); sources.push({ cwd: stateDir, path: item.relativePath }); }
    catch (error) { if ((error as NodeJS.ErrnoException).code !== "ENOENT") throw error; }
  }
  sources.push(...await authorizedAgentSources(stateDir, authority, sources));
  for (const source of await userFileStatePaths(OPENCLAW_DIR, slug)) {
    if (!sources.some(item => item.cwd === source.cwd && item.path === source.path)) sources.push(source);
  }
  return sources;
}

function assertRetainedSourceAnchors(stores: readonly PostgresAgentExport[], authority: FleetBrokerAgentAnchor[]) {
  if (stores.length !== authority.length) throw new Error("Retained source is missing an authorized agent anchor");
  for (const { store, anchor } of stores) {
    const expected = authority.find(candidate => candidate.agentId === store.agentId);
    if (!expected || anchor.storeId !== expected.storeId || anchor.schema !== expected.schema) {
      throw new Error(`Retained source agent anchor does not match migration authority: ${store.agentId}`);
    }
  }
}

// A rolling Builder upgrade retains its gateway assignment. A surge ID
// names the replacement Pod and has no cross-gateway migration journal.
export function finalSourceAnchorReader(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, sourceHeld: boolean) {
  const prefix = `surge-${deps.gatewayId}-`;
  if (body.configTransferMode !== USER_SYSTEM_CONFIG_TRANSFER || deps.adapter.isIsolatedGateway?.() !== true ||
      !body.migrationId.startsWith(prefix)) return deps.adapter.sourceMigrationAgentAnchors;
  const target = body.migrationId.slice(prefix.length);
  if (!sourceHeld || !target || !process.env.POD_UID || target === process.env.POD_UID) {
    throw new Error("Configured Builder surge requires a held source and a distinct target");
  }
  const assigned = deps.adapter.sourceAssignedAgentAnchors;
  if (!assigned) throw new Error("Configured Builder surge requires assigned anchors");
  return async (slug: string, migrationId: string) => {
    const anchors = await assigned(slug, migrationId);
    if (await deps.surgeSourceOpenClawHeld?.({ slug, migrationId }) !== true) {
      throw new Error("Configured Builder source lost its hold during anchor lookup");
    }
    return anchors;
  };
}

export async function retainedSourceExport(deps: MigrationHandlerDeps, body: PushRsyncStateRequestBody, signal: AbortSignal, sourceHeld: boolean) {
  const readCustody = deps.adapter.sourceMigrationIdentityCustody;
  const readAnchors = finalSourceAnchorReader(deps, body, sourceHeld);
  if (!readCustody || !readAnchors) throw new Error("Retained source requires current migration anchor authority");
  const manifest = await readActivationManifest(OPENCLAW_DIR, body.slug);
  const custody = await readCustody(body.slug, body.migrationId);
  if (!manifest.sourceWorkspaceIdentities) throw new Error("Retained source requires retained workspace identity custody");
  assertSourceIdentityCustody(manifest.sourceWorkspaceIdentities, custody);
  if (custody.gatewayId !== deps.gatewayId || custody.podUid !== process.env.POD_UID) throw new Error("Retained source custody addresses another allocation");
  const agents = [{ agentId: manifest.agentId, agent: manifest.agent }, ...manifest.projectAgents];
  const authority = await readAnchors(body.slug, body.migrationId);
  if (!authorityBelongsToUser(authority, body.slug) || agents.some(agent => !authority.some(anchor => anchor.agentId === agent.agentId))) {
    throw new Error("Retained source manifest roster does not match migration anchor authority");
  }
  const stateDir = resolveOpenClawStateDir();
  const plan = configuredUserPortableStatePlanFromConfig({ agents: { entries: Object.fromEntries(agents.map(agent => [agent.agentId, agent.agent])) } }, stateDir);
  assertConfiguredUserPortableStatePlanOnDisk(stateDir, plan);
  const sources = await retainedSourcePaths(plan, stateDir, body.slug, authority);
  const postgres = await planPostgresAgentExport(sources, signal);
  assertRetainedSourceAnchors(postgres, authority);
  const assertCurrent = async () => {
    signal.throwIfAborted();
    assertSourceIdentityCustody(custody, await readCustody(body.slug, body.migrationId));
    if ((sourceHeld && await deps.surgeSourceOpenClawHeld?.({ migrationId: body.migrationId, slug: body.slug }) !== true) ||
        !isDeepStrictEqual(await readAnchors(body.slug, body.migrationId), authority) ||
        !isDeepStrictEqual(await readActivationManifest(OPENCLAW_DIR, body.slug), manifest)) {
      throw new Error("Retained source migration export authority changed");
    }
    signal.throwIfAborted();
  };
  await assertCurrent();
  return { sources, assertCurrent, postgres };
}

export async function maybeMaterializeActivationManifest(
  deps: MigrationHandlerDeps,
  body: MigrationRequestBody & { includeActivationManifest?: boolean },
  options: { signal: AbortSignal; timeoutMs: number; preserveForRollback?: boolean; sourceHeld?: boolean; convergeSource?: boolean },
): Promise<{ source: { cwd: string; path: string } | null; cleanup: () => Promise<void> }> {
  if (body.includeActivationManifest !== true && !options.preserveForRollback) {
    return { source: null, cleanup: async () => undefined };
  }
  if (!deps.adapter.exportOpenClawActivationManifest) {
    throw new Error("source gateway cannot export an OpenClaw activation manifest");
  }
  let manifest;
  if (options.preserveForRollback) {
    manifest = await readActivationManifest(OPENCLAW_DIR, body.slug).catch((error: NodeJS.ErrnoException) => {
      if (error.code === "ENOENT") return null;
      throw error;
    });
    if (manifest && !manifest.sourceWorkspaceIdentities && !options.sourceHeld) throw new Error("Retained source activation has no original workspace identity capture");
  }
  manifest ??= await deps.adapter.exportOpenClawActivationManifest(body.slug, options);
  if (options.preserveForRollback && !options.sourceHeld) {
    const readCustody = deps.adapter.sourceMigrationIdentityCustody;
    if (!readCustody) throw new Error("Source rollback requires current identity custody");
    const custody = await readCustody(body.slug, body.migrationId);
    manifest = await captureSourceWorkspaceIdentities(manifest, resolveOpenClawStateDir(), custody);
    assertSourceIdentityCustody(custody, await readCustody(body.slug, body.migrationId));
  }
  if (options.preserveForRollback) await writeActivationManifest(OPENCLAW_DIR, manifest);
  if (body.includeActivationManifest !== true) return { source: null, cleanup: async () => undefined };
  const tmpDir = await fs.mkdtemp(path.join(os.tmpdir(), `migration-activation-${body.migrationId}-`));
  try {
    const source = await writeActivationManifest(tmpDir, manifest);
    return {
      source,
      cleanup: async () => {
        await fs.rm(tmpDir, { recursive: true, force: true }).catch(() => undefined);
      },
    };
  } catch (err) {
    await fs.rm(tmpDir, { recursive: true, force: true }).catch(() => undefined);
    throw err;
  }
}

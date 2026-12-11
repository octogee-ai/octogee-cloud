import * as fs from "fs";
import * as path from "path";
import { createHash } from "node:crypto";
import { DatabaseSync } from "node:sqlite";
import { readPostgresAgentAnchor, writeAgentStore } from "./agent-postgres.js";
import {
  buildCodexAuthProfilesStore,
  buildClaudeCliAuthProfilesStore,
  buildClaudeCliNativeCredentialsJson,
  buildGooglePlanAuthProfilesStore,
  CLAUDE_CLI_DEFAULT_PROFILE_ID,
  GOOGLE_PLAN_DEFAULT_PROFILE_ID,
  OPENAI_CODEX_DEFAULT_PROFILE_ID,
  parseGooglePlanCredentialObject,
} from "./model-credential-materializer.js";
import {
  deleteAuthProfileStore,
  readAuthProfileState,
  readAuthProfileStore,
  SHARED_MAIN_AGENT_ID,
  writeAuthProfileStore,
  type AuthProfileRuntimeAdapter,
} from "./auth-profile-store.js";
import type { GatewayRpcClient } from "./gateway-rpc.js";
import { deriveCodexAuthHealth } from "./codex-auth-health.js";
import {
  agentModelTokenProfileEntry,
  openAiBrokerProfileEntry,
  openRouterBrokerProfileEntry,
  vertexBrokerProfileEntry,
  metaBrokerProfileEntry,
} from "./agent-model-token-materializer.js";
import { configuredPlatformVertexBaseUrl } from "./platform-vertex-env.js";

export type ByosubProvider = "openai" | "anthropic" | "google";

export interface ByosubRestorePlanItem {
  agentId: string;
  provider: ByosubProvider;
  secretName: string;
  openclawDir: string;
}

/**
 * Every rostered agent id, from either roster form.
 *
 * 2026.7.2 rewrites `agents.list` into keyed `agents.entries` at pre-boot, so on
 * a current pod the list form is simply absent. Reading only `.list` there
 * returns [] and turns every caller into a silent no-op — the model-ready boot
 * sweep, git-identity hydration, byosub syncback and the broker-profile retry
 * all quietly stop working. Entries win when both are present: the migration
 * leaves the pre-migration list behind, so it is the stale copy.
 */
export function agentIdsFromConfig(config: unknown): string[] {
  const agents = (config as { agents?: unknown } | null | undefined)?.agents;
  const entries = (agents as { entries?: unknown } | null | undefined)?.entries;
  if (entries && typeof entries === "object" && !Array.isArray(entries)) {
    // A nulled key is how a removal deletes an agent in openclaw's merge-patch;
    // reporting it would hand callers an agent that no longer exists.
    return Object.entries(entries as Record<string, unknown>)
      .filter(([id, entry]) => id.length > 0 && entry !== null && entry !== undefined)
      .map(([id]) => id);
  }
  const list = (agents as { list?: unknown } | null | undefined)?.list;
  if (!Array.isArray(list)) return [];
  return list
    .map((a) =>
      a && typeof a === "object" ? (a as { id?: unknown }).id : undefined,
    )
    .filter((id): id is string => typeof id === "string" && id.length > 0);
}

const SAFE_AGENT_ID = /^[a-z0-9-]{1,64}$/;

export function isSafeAgentId(agentId: string): boolean {
  return typeof agentId === "string" && SAFE_AGENT_ID.test(agentId);
}

export function codexHomeDir(openclawDir: string, agentId: string): string {
  return path.join(openclawDir, "agents", agentId, "agent", "codex-home");
}

export function codexAuthJsonPath(openclawDir: string, agentId: string): string {
  return path.join(codexHomeDir(openclawDir, agentId), "auth.json");
}

export function claudeCliNativeCredentialsPath(homeDir: string): string {
  return path.join(homeDir, ".claude", ".credentials.json");
}

export function codexStagingHomeDir(
  openclawDir: string,
  agentId: string,
): string {
  return path.join(
    openclawDir,
    "agents",
    agentId,
    "agent",
    "codex-home.staging",
  );
}

export function codexStagingAuthJsonPath(
  openclawDir: string,
  agentId: string,
): string {
  return path.join(codexStagingHomeDir(openclawDir, agentId), "auth.json");
}

export function codexAgentDir(openclawDir: string, agentId: string): string {
  return path.join(openclawDir, "agents", agentId, "agent");
}

export function sharedAuthAgentDir(openclawDir: string): string {
  return codexAgentDir(openclawDir, SHARED_MAIN_AGENT_ID);
}

const SUBSCRIPTION_PROFILE_IDS: Record<ByosubProvider, string> = {
  openai: OPENAI_CODEX_DEFAULT_PROFILE_ID,
  anthropic: CLAUDE_CLI_DEFAULT_PROFILE_ID,
  google: GOOGLE_PLAN_DEFAULT_PROFILE_ID,
};

export async function removeSubscriptionProfiles(
  agentDir: string,
  providers: readonly ByosubProvider[],
): Promise<boolean> {
  const store = await readAuthProfileStore(agentDir) as { profiles?: unknown } | null;
  const profiles = store?.profiles;
  if (!profiles || typeof profiles !== "object" || Array.isArray(profiles)) return false;
  const next = { ...(profiles as Record<string, unknown>) };
  let removed = false;
  for (const provider of providers) {
    const profileId = SUBSCRIPTION_PROFILE_IDS[provider];
    if (Object.prototype.hasOwnProperty.call(next, profileId)) {
      delete next[profileId];
      removed = true;
    }
  }
  if (!removed) return false;
  if (Object.keys(next).length === 0) {
    await deleteAuthProfileStore(agentDir);
  } else {
    await writeAuthProfileStore(agentDir, { ...store, profiles: next });
  }
  return true;
}

export function codexAuthStatePath(
  openclawDir: string,
  agentId: string,
): string {
  return path.join(codexAgentDir(openclawDir, agentId), "auth-state.json");
}

const CANONICAL_AGENT_AUTH_PROFILE_IDS = new Set([
  "anthropic:default",
  "platform-openrouter:default",
  "platform-openai:default",
  "platform-vertex:default",
  "platform-meta:default",
]);

const SESSION_RUNTIME_STATE_FIELDS = [
  "providerOverride",
  "modelOverride",
  "modelOverrideSource",
  "modelOverrideRouteResolution",
  "modelOverrideFallbackOriginProvider",
  "modelOverrideFallbackOriginModel",
  "modelFallback",
  "authProfileOverride",
  "authProfileOverrideSource",
  "authProfileOverrideCompactionCount",
  "liveModelSwitchPending",
  "modelProvider",
  "model",
  "modelSelectionLocked",
  "agentHarnessId",
  "agentRuntimeOverride",
  "fallbackNotice",
  "contextTokens",
  "systemPromptReport",
  "cliSessionIds",
  "cliSessionBindings",
  "acpSessionBinding",
  "acp",
  "claudeCliSessionId",
  "pluginOwnerId",
  "pluginExtensions",
  "initializationPending",
  "spawnedCwd",
  "execHost",
  "execSecurity",
  "execAsk",
  "execNode",
  "execCwd",
  "elevatedLevel",
  "toolOverrides",
] as const;

function removeIfPresent(targetPath: string): boolean {
  if (!fs.existsSync(targetPath)) return false;
  fs.rmSync(targetPath, { force: true });
  return true;
}

function removeDirIfPresent(targetPath: string): boolean {
  if (!fs.existsSync(targetPath)) return false;
  fs.rmSync(targetPath, { recursive: true, force: true });
  return true;
}

async function scrubOauthProfiles(
  agentDir: string,
  agentId: string,
  authProfileRuntime?: AuthProfileRuntimeAdapter,
): Promise<boolean> {
  const storeOptions = authProfileRuntime ? { runtime: authProfileRuntime } : undefined;
  const store = await readAuthProfileStore(agentDir, storeOptions);
  const current = store && typeof store === "object" && !Array.isArray(store)
    ? store as Record<string, unknown>
    : {};
  const profiles = {
    "anthropic:default": agentModelTokenProfileEntry(agentId),
    "platform-openrouter:default": openRouterBrokerProfileEntry(agentId),
    "platform-openai:default": openAiBrokerProfileEntry(agentId),
    ...(process.env.PLATFORM_META_BASE_URL?.trim()
      ? { "platform-meta:default": metaBrokerProfileEntry(agentId) }
      : {}),
    ...(configuredPlatformVertexBaseUrl()
      ? { "platform-vertex:default": vertexBrokerProfileEntry(agentId) }
      : {}),
  };
  if (JSON.stringify((current as { profiles?: unknown }).profiles) === JSON.stringify(profiles)) {
    if (!authProfileRuntime) {
      fs.chmodSync(agentDir, 0o700);
      fs.chmodSync(path.join(agentDir, "openclaw-agent.sqlite"), 0o600);
    }
    return false;
  }
  await writeAuthProfileStore(agentDir, {
    ...current,
    profiles,
  }, storeOptions);
  return true;
}

function projectAgentModelsJson(agentDir: string, providers: Record<string, unknown>): boolean {
  const modelsPath = path.join(agentDir, "models.json");
  const desired = { providers };
  fs.mkdirSync(agentDir, { recursive: true, mode: 0o700 });
  fs.chmodSync(agentDir, 0o700);
  let fd: number | undefined;
  try {
    fd = fs.openSync(modelsPath, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW | fs.constants.O_NONBLOCK);
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    if (code !== "ENOENT" && code !== "ELOOP") throw error;
  }
  if (fd !== undefined) {
    try {
      if (!fs.fstatSync(fd).isFile()) throw new Error("model projection is not a regular file");
      const current: unknown = JSON.parse(fs.readFileSync(fd, "utf8"));
      if (JSON.stringify(current) === JSON.stringify(desired)) {
        fs.fchmodSync(fd, 0o600);
        return false;
      }
    } finally { fs.closeSync(fd); }
  }
  const staging = fs.mkdtempSync(path.join(agentDir, ".octogee-models-"));
  try {
    const pending = path.join(staging, "models.json");
    fs.writeFileSync(pending, `${JSON.stringify(desired, null, 2)}\n`, { flag: "wx", mode: 0o600 });
    fs.renameSync(pending, modelsPath);
  } finally { fs.rmSync(staging, { recursive: true, force: true }); }
  return true;
}

function readPersistedSessions(openclawDir: string, agentId: string): {
  sessionsPath: string;
  sessions: Record<string, unknown>;
} | null {
  const sessionsPath = path.join(openclawDir, "agents", agentId, "sessions", "sessions.json");
  if (!fs.existsSync(sessionsPath)) return null;
  const raw = fs.readFileSync(sessionsPath, "utf8");
  let sessions: unknown;
  try {
    sessions = JSON.parse(raw);
  } catch {
    throw new Error(`user oauth purge: ${sessionsPath} is not valid JSON`);
  }
  if (!sessions || typeof sessions !== "object" || Array.isArray(sessions)) {
    throw new Error(`user oauth purge: ${sessionsPath} is not a session map`);
  }
  return { sessionsPath, sessions: sessions as Record<string, unknown> };
}

function recordValue(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value)
    ? value as Record<string, unknown>
    : {};
}

function unsupportedProvider(provider: unknown, allowedProviderIds: ReadonlySet<string>): boolean {
  if (typeof provider !== "string" || allowedProviderIds.size === 0) return false;
  return !allowedProviderIds.has(provider);
}

function unsupportedModel(
  provider: unknown,
  model: unknown,
  allowedModelRefs: ReadonlySet<string>,
): boolean {
  if (typeof model !== "string" || allowedModelRefs.size === 0) return false;
  if (allowedModelRefs.has(model)) return false;
  return typeof provider !== "string" || !allowedModelRefs.has(`${provider}/${model}`);
}

function directAgentRuntime(runtimeId: unknown): boolean {
  if (typeof runtimeId !== "string") return false;
  return runtimeId.trim().length > 0 && runtimeId !== "openclaw";
}

function unsafeSessionModelSelection(
  entry: Record<string, unknown>,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
  allowedProviderIds: ReadonlySet<string>,
): boolean {
  const providers = [entry.providerOverride, entry.modelProvider];
  if (providers.some((provider) =>
    provider === "claude-cli" ||
    provider === "openai-codex" ||
    provider === "google-plan" ||
    provider === "google" ||
    unsupportedProvider(provider, allowedProviderIds)
  )) return true;
  const selections = [
    [entry.providerOverride, entry.modelOverride],
    [entry.modelProvider, entry.model],
    [entry.providerOverride, entry.modelOverrideFallbackOriginModel],
  ];
  if (selections.some(([provider, model]) => unsupportedModel(provider, model, allowedModelRefs))) {
    return true;
  }
  return selections.some(([, model]) =>
    typeof model === "string" &&
    (model.startsWith("claude-cli/") || directRuntimeModelRefs.has(model))
  );
}

function unsafeSessionExecutionState(entry: Record<string, unknown>): boolean {
  const executableFields = [
    entry.toolOverrides,
    entry.execHost,
    entry.execSecurity,
    entry.execAsk,
    entry.execNode,
    entry.execCwd,
    entry.elevatedLevel,
    entry.acpSessionBinding,
    entry.acp,
    entry.pluginExtensions,
  ];
  if (executableFields.some((state) => state !== undefined)) return true;
  const sessionRuntimeIds = [
    ...Object.keys(recordValue(entry.cliSessionIds)),
    ...Object.keys(recordValue(entry.cliSessionBindings)),
  ];
  return directAgentRuntime(entry.agentRuntimeOverride) ||
    directAgentRuntime(entry.agentHarnessId) ||
    sessionRuntimeIds.some(directAgentRuntime) ||
    entry.pluginOwnerId === "codex" ||
    typeof entry.claudeCliSessionId === "string";
}

function unsafeSessionAuthProfile(entry: Record<string, unknown>): boolean {
  const profile = entry.authProfileOverride;
  return typeof profile === "string" && !CANONICAL_AGENT_AUTH_PROFILE_IDS.has(profile);
}

function unsafeSessionFallback(
  entry: Record<string, unknown>,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
): boolean {
  const fallback = recordValue(entry.modelFallback);
  if (
    fallback.prevProvider === "claude-cli" ||
    fallback.prevProvider === "openai-codex" ||
    fallback.prevProvider === "google-plan" ||
    fallback.prevProvider === "google"
  ) return true;
  const profile = fallback.prevAuthProfileOverride;
  if (typeof profile === "string" && !CANONICAL_AGENT_AUTH_PROFILE_IDS.has(profile)) return true;
  const model = fallback.prevModel;
  if (typeof model !== "string") return false;
  if (model.startsWith("claude-cli/") || directRuntimeModelRefs.has(model)) return true;
  return unsupportedModel(fallback.prevProvider, model, allowedModelRefs);
}

function sessionUsesUserOauthRuntime(
  value: unknown,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
  allowedProviderIds: ReadonlySet<string>,
): boolean {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const entry = value as Record<string, unknown>;
  return [
    unsafeSessionModelSelection(
      entry,
      directRuntimeModelRefs,
      allowedModelRefs,
      allowedProviderIds,
    ),
    unsafeSessionExecutionState(entry),
    unsafeSessionAuthProfile(entry),
    unsafeSessionFallback(entry, directRuntimeModelRefs, allowedModelRefs),
  ].some(Boolean);
}

function clearSessionRuntimeState(value: unknown): boolean {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const entry = value as Record<string, unknown>;
  let changed = false;
  for (const field of SESSION_RUNTIME_STATE_FIELDS) {
    if (Object.prototype.hasOwnProperty.call(entry, field)) {
      delete entry[field];
      changed = true;
    }
  }
  return changed;
}

function resetPersistedSessions(
  persisted: { sessionsPath: string; sessions: Record<string, unknown> } | null,
): number {
  if (!persisted) return 0;
  const { sessionsPath, sessions } = persisted;
  const resetCount = Object.keys(sessions).length;
  if (resetCount === 0) return 0;
  const tmpPath = `${sessionsPath}.oauth-purge.tmp`;
  try {
    fs.writeFileSync(tmpPath, "{}\n", { mode: 0o600 });
    fs.chmodSync(tmpPath, 0o600);
    fs.renameSync(tmpPath, sessionsPath);
  } catch (error) {
    removeTempFile(tmpPath);
    throw error;
  }
  return resetCount;
}

const SESSION_SCRUB_BUSY_TIMEOUT_MS = 30_000;
const MAX_RPC_SESSION_PAGES = 100;

export interface SessionScrubPatchParams {
  key: string;
  model: null;
  execHost: null;
  execSecurity: null;
  execAsk: null;
  execNode: null;
  elevatedLevel: null;
}

export type SessionScrubGatewayRpc = Pick<GatewayRpcClient, "sessionsList" | "sessionsReset"> & {
  sessionsPatch?: (params: SessionScrubPatchParams) => Promise<unknown>;
  request?: (method: string, params: Record<string, unknown>) => Promise<unknown>;
};

async function clearSessionOverridesViaRpc(
  rpc: SessionScrubGatewayRpc,
  key: string,
): Promise<void> {
  const patch: SessionScrubPatchParams = {
    key,
    model: null,
    execHost: null,
    execSecurity: null,
    execAsk: null,
    execNode: null,
    elevatedLevel: null,
  };
  if (rpc.sessionsPatch) {
    await rpc.sessionsPatch(patch);
    return;
  }
  if (rpc.request) {
    await rpc.request("sessions.patch", { ...patch });
    return;
  }
  throw new Error("user oauth purge: gateway RPC must provide sessionsPatch or request for sessions.patch");
}

function sessionSummaryNeedsReset(
  summary: Record<string, unknown>,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
  allowedProviderIds: ReadonlySet<string>,
): boolean {
  const hasRuntimeFields = SESSION_RUNTIME_STATE_FIELDS.some((field) =>
    Object.prototype.hasOwnProperty.call(summary, field),
  );
  if (!hasRuntimeFields) return true;
  return sessionUsesUserOauthRuntime(
    summary,
    directRuntimeModelRefs,
    allowedModelRefs,
    allowedProviderIds,
  );
}

async function scrubUnsafeAgentSessionsViaRpc(
  rpc: SessionScrubGatewayRpc,
  agentId: string,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
  allowedProviderIds: ReadonlySet<string>,
): Promise<number> {
  const resetKeys = new Set<string>();
  let offset: number | undefined;
  let completed = false;
  for (let page = 0; page < MAX_RPC_SESSION_PAGES; page += 1) {
    const listed = await rpc.sessionsList({
      agentId,
      includeGlobal: true,
      includeUnknown: true,
      archived: "all",
      ...(offset !== undefined ? { offset } : {}),
    });
    for (const session of listed.sessions) {
      if (resetKeys.has(session.key)) continue;
      if (
        !sessionSummaryNeedsReset(
          session as unknown as Record<string, unknown>,
          directRuntimeModelRefs,
          allowedModelRefs,
          allowedProviderIds,
        )
      ) continue;
      await clearSessionOverridesViaRpc(rpc, session.key);
      await rpc.sessionsReset({ key: session.key, agentId, reason: "reset" });
      resetKeys.add(session.key);
    }
    if (!listed.hasMore) {
      completed = true;
      break;
    }
    if (typeof listed.nextOffset !== "number" || listed.nextOffset <= (offset ?? 0)) {
      throw new Error(`user oauth purge: sessions.list pagination stalled for ${agentId}`);
    }
    offset = listed.nextOffset;
  }
  if (!completed) {
    throw new Error(`user oauth purge: sessions.list exceeded ${MAX_RPC_SESSION_PAGES} pages for ${agentId}`);
  }
  return resetKeys.size;
}

async function scrubUnsafeAgentSessionsOffline(
  openclawDir: string,
  agentId: string,
  directRuntimeModelRefs: ReadonlySet<string>,
  allowedModelRefs: ReadonlySet<string>,
  allowedProviderIds: ReadonlySet<string>,
): Promise<number> {
  const dbPath = path.join(openclawDir, "agents", agentId, "agent", "openclaw-agent.sqlite");
  if (!fs.existsSync(dbPath)) return 0;
  const anchor = readPostgresAgentAnchor(dbPath);
  if (anchor) return writeAgentStore(anchor, async (client, schema) => {
    const { rows } = await client.query(`SELECT session_key, entry_json FROM ${schema}.session_nodes FOR UPDATE`);
    let scrubbed = 0;
    for (const row of rows) {
      const entry = typeof row.entry_json === "string" ? JSON.parse(row.entry_json) : row.entry_json;
      if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
        throw new Error(`user oauth purge: ${dbPath} session ${String(row.session_key)} is not an object`);
      }
      if (!sessionUsesUserOauthRuntime(entry, directRuntimeModelRefs, allowedModelRefs, allowedProviderIds) ||
          !clearSessionRuntimeState(entry)) continue;
      await client.query(`UPDATE ${schema}.session_nodes SET entry_json = $1 WHERE session_key = $2`,
        [JSON.stringify(entry), row.session_key]);
      scrubbed++;
    }
    return scrubbed;
  });
  const db = new DatabaseSync(dbPath);
  try {
    db.exec(`PRAGMA busy_timeout = ${SESSION_SCRUB_BUSY_TIMEOUT_MS};`);
    const table = db.prepare(
      "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'session_nodes'",
    ).get();
    if (!table) return 0;
    const rows = db.prepare("SELECT session_key, entry_json FROM session_nodes").all();
    const update = db.prepare(
      "UPDATE session_nodes SET entry_json = ? WHERE session_key = ?",
    );
    let scrubbed = 0;
    db.exec("BEGIN IMMEDIATE");
    for (const row of rows) {
      if (typeof row.entry_json !== "string") continue;
      let entry: unknown;
      try {
        entry = JSON.parse(row.entry_json);
      } catch {
        throw new Error(
          `user oauth purge: ${dbPath} session ${String(row.session_key)} is not valid JSON`,
        );
      }
      if (!entry || typeof entry !== "object" || Array.isArray(entry)) {
        throw new Error(
          `user oauth purge: ${dbPath} session ${String(row.session_key)} is not an object`,
        );
      }
      if (
        !sessionUsesUserOauthRuntime(
          entry,
          directRuntimeModelRefs,
          allowedModelRefs,
          allowedProviderIds,
        ) ||
        !clearSessionRuntimeState(entry)
      ) continue;
      update.run(JSON.stringify(entry), row.session_key);
      scrubbed++;
    }
    db.exec("COMMIT");
    return scrubbed;
  } catch (error) {
    try {
      db.exec("ROLLBACK");
    } catch {
      // The original error is more useful when no transaction was active.
    }
    throw error;
  } finally {
    db.close();
  }
}

export interface UserOauthRuntimePurgeResult {
  removedFiles: number;
  removedDirectories: number;
  scrubbedProfileStores: number;
  resetSessions: number;
  affectedAgentIds: string[];
}

interface UserOauthRuntimePurgeOptions {
  openclawDir: string;
  homeDir: string;
  agentIds: readonly string[];
  resetSessionStores?: boolean;
  directRuntimeModelRefs?: readonly string[];
  allowedModelRefs?: readonly string[];
  allowedProviderIds?: readonly string[];
  modelProviders?: Record<string, unknown>;
  gatewayRpc?: SessionScrubGatewayRpc;
  authProfileRuntime?: AuthProfileRuntimeAdapter;
}

function purgeNativeCredentialArtifacts(
  homeDir: string,
  agentIds: readonly string[],
  affectedAgentIds: Set<string>,
): number {
  const nativeCredential = claudeCliNativeCredentialsPath(homeDir);
  let removedFiles = 0;
  for (const candidate of [nativeCredential, `${nativeCredential}.tmp`]) {
    if (removeIfPresent(candidate)) removedFiles++;
  }
  if (removedFiles > 0) agentIds.forEach((agentId) => affectedAgentIds.add(agentId));
  return removedFiles;
}

async function purgeAgentOauthRuntime(
  opts: UserOauthRuntimePurgeOptions,
  agentId: string,
  runtime: {
    directRuntimeModelRefs: ReadonlySet<string>;
    allowedModelRefs: ReadonlySet<string>;
    allowedProviderIds: ReadonlySet<string>;
    affectedAgentIds: Set<string>;
  },
): Promise<Pick<UserOauthRuntimePurgeResult, "removedFiles" | "removedDirectories" | "scrubbedProfileStores" | "resetSessions">> {
  const persistedSessions = readPersistedSessions(opts.openclawDir, agentId);
  const unsafePersistedSession = Object.values(persistedSessions?.sessions ?? {}).some((session) =>
    sessionUsesUserOauthRuntime(
      session,
      runtime.directRuntimeModelRefs,
      runtime.allowedModelRefs,
      runtime.allowedProviderIds,
    )
  );
  if (unsafePersistedSession) runtime.affectedAgentIds.add(agentId);
  let resetSessions = opts.gatewayRpc
    ? await scrubUnsafeAgentSessionsViaRpc(
      opts.gatewayRpc,
      agentId,
      runtime.directRuntimeModelRefs,
      runtime.allowedModelRefs,
      runtime.allowedProviderIds,
    )
    : await scrubUnsafeAgentSessionsOffline(
      opts.openclawDir,
      agentId,
      runtime.directRuntimeModelRefs,
      runtime.allowedModelRefs,
      runtime.allowedProviderIds,
    );
  let removedFiles = 0;
  const authJson = codexAuthJsonPath(opts.openclawDir, agentId);
  for (const candidate of [authJson, `${authJson}.tmp`, `${authJson}.promote.tmp`]) {
    if (!removeIfPresent(candidate)) continue;
    removedFiles++;
    runtime.affectedAgentIds.add(agentId);
  }
  const removedDirectories = removeDirIfPresent(codexStagingHomeDir(opts.openclawDir, agentId))
    ? 1
    : 0;
  if (removedDirectories > 0) runtime.affectedAgentIds.add(agentId);
  const agentDir = codexAgentDir(opts.openclawDir, agentId);
  const scrubbedProfileStores = await scrubOauthProfiles(agentDir, agentId, opts.authProfileRuntime) ? 1 : 0;
  if (scrubbedProfileStores > 0) runtime.affectedAgentIds.add(agentId);
  if (projectAgentModelsJson(agentDir, opts.modelProviders ?? {})) {
    runtime.affectedAgentIds.add(agentId);
  }
  if (opts.resetSessionStores !== false && runtime.affectedAgentIds.has(agentId)) {
    resetSessions += resetPersistedSessions(persistedSessions);
  }
  return { removedFiles, removedDirectories, scrubbedProfileStores, resetSessions };
}

export async function purgeUserOauthRuntimeArtifacts(
  opts: UserOauthRuntimePurgeOptions,
): Promise<UserOauthRuntimePurgeResult> {
  const agentIds = Array.from(new Set(opts.agentIds));
  for (const agentId of agentIds) {
    if (!isSafeAgentId(agentId)) {
      throw new Error(`user oauth purge: unsafe agent id ${JSON.stringify(agentId)}`);
    }
  }

  let removedFiles = 0;
  let removedDirectories = 0;
  let scrubbedProfileStores = 0;
  let resetSessions = 0;
  const affectedAgentIds = new Set<string>();
  const directRuntimeModelRefs = new Set(opts.directRuntimeModelRefs ?? []);
  const allowedModelRefs = new Set(opts.allowedModelRefs ?? []);
  const allowedProviderIds = new Set(opts.allowedProviderIds ?? []);
  removedFiles += purgeNativeCredentialArtifacts(opts.homeDir, agentIds, affectedAgentIds);

  for (const agentId of agentIds) {
    const result = await purgeAgentOauthRuntime(opts, agentId, {
      directRuntimeModelRefs,
      allowedModelRefs,
      allowedProviderIds,
      affectedAgentIds,
    });
    removedFiles += result.removedFiles;
    removedDirectories += result.removedDirectories;
    scrubbedProfileStores += result.scrubbedProfileStores;
    resetSessions += result.resetSessions;
  }

  return {
    removedFiles,
    removedDirectories,
    scrubbedProfileStores,
    resetSessions,
    affectedAgentIds: [...affectedAgentIds],
  };
}

// codexAuthProfilesPath retired in 2026.6 — auth-profiles is now a SQLite
// row in {agentDir}/openclaw-agent.sqlite (upstream PR #89102). Use
// readAuthProfileStore / writeAuthProfileStore from auth-profile-store.ts.

/**
 * Reads the codex auth-state payload as text — preferring the SQLite
 * auth_profile_state row (openclaw v2026.6.5+) and falling back to the
 * legacy auth-state.json file when the SQLite row is absent. Returns null
 * when neither source has data.
 *
 * Keeps the text-in / health-out contract of `deriveCodexAuthHealth`
 * unchanged.
 */
export async function readCodexAuthStateText(
  openclawDir: string,
  agentId: string,
): Promise<string | null> {
  const stateRow = await readAuthProfileState(codexAgentDir(openclawDir, agentId));
  if (stateRow !== null) return JSON.stringify(stateRow);
  try {
    return fs.readFileSync(codexAuthStatePath(openclawDir, agentId), "utf8");
  } catch {
    return null;
  }
}

export function shouldRestoreCodexCredential(opts: {
  usableCodexProfilePresent: boolean;
  authStateText: string | null;
  profileId: string;
  now: number;
}): "write" | "skip" {
  if (!opts.usableCodexProfilePresent) return "write";
  if (
    deriveCodexAuthHealth(opts.authStateText, opts.profileId, opts.now) ===
    "needs_reauth"
  ) {
    return "write";
  }
  return "skip";
}

function removeTempFile(tmp: string | undefined): void {
  if (!tmp) return;
  try {
    fs.rmSync(tmp, { force: true });
  } catch {
    // best-effort temp cleanup
  }
}

function ensurePrivateDir(dir: string): void {
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  fs.chmodSync(dir, 0o700);
}

function profileStoreProfiles(store: unknown): Record<string, unknown> | null {
  const profiles = (store as { profiles?: unknown } | null | undefined)?.profiles;
  return profiles && typeof profiles === "object" && !Array.isArray(profiles)
    ? (profiles as Record<string, unknown>)
    : null;
}

function hasUsableCodexDefaultProfile(store: unknown): boolean {
  const profile = profileStoreProfiles(store)?.[
    OPENAI_CODEX_DEFAULT_PROFILE_ID
  ];
  if (!profile || typeof profile !== "object" || Array.isArray(profile)) {
    return false;
  }
  const fields = profile as Record<string, unknown>;
  return (
    fields.type === "oauth" &&
    typeof fields.access === "string" &&
    fields.access.length > 0 &&
    typeof fields.refresh === "string" &&
    fields.refresh.length > 0
  );
}

function hasUsableGooglePlanDefaultProfile(store: unknown): boolean {
  const profile = profileStoreProfiles(store)?.[
    GOOGLE_PLAN_DEFAULT_PROFILE_ID
  ];
  if (!profile || typeof profile !== "object" || Array.isArray(profile)) {
    return false;
  }
  try {
    parseGooglePlanCredentialObject(profile);
    return (profile as { provider?: unknown }).provider === "google";
  } catch {
    return false;
  }
}

async function alignCodexProfileProvider(agentDir: string, store: unknown, onAligned: () => void): Promise<void> {
  if (!hasUsableCodexDefaultProfile(store)) return;
  const profile = profileStoreProfiles(store)![OPENAI_CODEX_DEFAULT_PROFILE_ID] as { provider: string };
  if (profile.provider === "openai") return;
  profile.provider = "openai";
  await writeAuthProfileStore(agentDir, store);
  onAligned();
}

async function writeMergedAuthProfileStore(
  agentDir: string,
  next: unknown,
  acceptExisting?: (store: unknown) => boolean,
): Promise<boolean> {
  const nextProfiles = profileStoreProfiles(next);
  const existing = await readAuthProfileStore(agentDir);
  if (acceptExisting && !acceptExisting(existing)) return false;
  if (!nextProfiles) {
    await writeAuthProfileStore(agentDir, next);
    return true;
  }
  const existingProfiles = profileStoreProfiles(existing);
  await writeAuthProfileStore(agentDir, {
    ...(next as Record<string, unknown>),
    profiles: { ...(existingProfiles ?? {}), ...nextProfiles },
  });
  return true;
}

async function restoreClaudeCliCredential(opts: {
  agentDir: string;
  payload: string;
  nativeHomeDir?: string;
}): Promise<{ nativeRestored: boolean }> {
  const nativeTarget = opts.nativeHomeDir
    ? claudeCliNativeCredentialsPath(opts.nativeHomeDir)
    : undefined;
  const nativeJson = nativeTarget
    ? buildClaudeCliNativeCredentialsJson(opts.payload)
    : null;

  let nativeTmp: string | undefined;
  try {
    if (nativeTarget && nativeJson !== null) {
      ensurePrivateDir(path.dirname(nativeTarget));
      nativeTmp = `${nativeTarget}.tmp`;
      fs.writeFileSync(nativeTmp, nativeJson, { mode: 0o600 });
      fs.chmodSync(nativeTmp, 0o600);
    }
    await writeMergedAuthProfileStore(
      opts.agentDir,
      buildClaudeCliAuthProfilesStore(opts.payload, Date.now()),
    );
    if (nativeTarget && nativeTmp) {
      fs.renameSync(nativeTmp, nativeTarget);
      fs.chmodSync(nativeTarget, 0o600);
      nativeTmp = undefined;
    }
    return { nativeRestored: Boolean(nativeTarget && nativeJson !== null) };
  } catch (err) {
    removeTempFile(nativeTmp);
    throw err;
  }
}

function profileEntry(store: unknown, profileId: string): Record<string, unknown> {
  const profile = profileStoreProfiles(store)?.[profileId];
  return profile && typeof profile === "object" ? profile as Record<string, unknown> : {};
}

function profileExpired(store: unknown, profileId: string): boolean {
  const { expires } = profileEntry(store, profileId);
  return typeof expires === "number" && Number.isFinite(expires) && expires > 0 && expires <= Date.now();
}

function canReplaceExpiredCredential(
  current: unknown,
  next: unknown,
  profileId: string,
  requireNewRefresh: boolean,
): boolean {
  const before = profileEntry(current, profileId);
  const after = profileEntry(next, profileId);
  if (typeof after.expires !== "number" || after.expires <= Date.now() || before.access === after.access) return false;
  if (typeof before.refresh !== "string") return false;
  if (!before.refresh.startsWith("openclaw-oauth-refresh-fence:v1:")) {
    return requireNewRefresh ? before.refresh !== after.refresh : true;
  }
  const failed = /^openclaw-oauth-refresh-fence:v1:[a-f0-9]{32}:failed:refresh:([a-f0-9]{64})$/u.exec(before.refresh);
  if (!failed) return false;
  const generation = createHash("sha256").update(JSON.stringify([
    "openclaw.oauth-refresh-generation", 1, profileId, before.provider, "refresh", after.refresh,
  ])).digest("hex");
  return failed[1] !== generation;
}

async function restoreOAuthProfileCredential(
  next: unknown,
  agentDir: string,
  profileId: string,
  requireNewRefresh: boolean,
  compare: boolean,
): Promise<boolean> {
  return writeMergedAuthProfileStore(agentDir, next, compare
    ? (current) =>
        profileExpired(current, profileId) &&
        canReplaceExpiredCredential(current, next, profileId, requireNewRefresh)
    : undefined,
  );
}

export function removeStaleCodexAuthJson(openclawDir: string, agentId: string): boolean {
  const authJson = codexAuthJsonPath(openclawDir, agentId);
  let removed = false;
  for (const candidate of [authJson, `${authJson}.tmp`, `${authJson}.promote.tmp`]) {
    removed = removeIfPresent(candidate) || removed;
  }
  return removed;
}

async function planCodexRestore(
  item: ByosubRestorePlanItem,
  agentDir: string,
  log: (m: string) => void,
): Promise<"write" | "skip" | "compare"> {
  if (removeStaleCodexAuthJson(item.openclawDir, item.agentId)) {
    log(`byosub: removed the stale codex-home auth.json for ${item.agentId} (OpenClaw reads only its auth store)`);
  }
  const store = await readAuthProfileStore(agentDir);
  const usableCodexProfilePresent = hasUsableCodexDefaultProfile(store);
  await alignCodexProfileProvider(agentDir, store, () => {
    log(`byosub: aligned ${item.agentId} ChatGPT credential with the OpenAI runtime provider`);
  });
  const action = shouldRestoreCodexCredential({
    usableCodexProfilePresent,
    authStateText: await readCodexAuthStateText(item.openclawDir, item.agentId),
    profileId: OPENAI_CODEX_DEFAULT_PROFILE_ID,
    now: Date.now(),
  });
  return usableCodexProfilePresent && profileExpired(store, OPENAI_CODEX_DEFAULT_PROFILE_ID) ? "compare" : action;
}

async function planGooglePlanRestore(
  item: ByosubRestorePlanItem,
  agentDir: string,
): Promise<"write" | "skip" | "compare"> {
  const store = await readAuthProfileStore(agentDir);
  const usableProfilePresent = hasUsableGooglePlanDefaultProfile(store);
  const action = shouldRestoreCodexCredential({
    usableCodexProfilePresent: usableProfilePresent,
    authStateText: await readCodexAuthStateText(item.openclawDir, item.agentId),
    profileId: GOOGLE_PLAN_DEFAULT_PROFILE_ID,
    now: Date.now(),
  });
  return usableProfilePresent && profileExpired(store, GOOGLE_PLAN_DEFAULT_PROFILE_ID)
    ? "compare"
    : action;
}

async function restoreRotatingOAuthItem(opts: {
  item: ByosubRestorePlanItem;
  agentDir: string;
  fetchSecret: (secretName: string) => Promise<string>;
  log: (m: string) => void;
}): Promise<"restored" | "skipped"> {
  const { item, agentDir, fetchSecret, log } = opts;
  const action = item.provider === "openai"
    ? await planCodexRestore(item, agentDir, log)
    : await planGooglePlanRestore(item, agentDir);
  if (action === "skip") {
    log(
      `byosub: ${item.agentId} healthy on-disk credential — conservative skip (openclaw owns it; not clobbering)`,
    );
    return "skipped";
  }
  const payload = await fetchSecret(item.secretName);
  const restoredProfile = item.provider === "google"
    ? await restoreOAuthProfileCredential(
        buildGooglePlanAuthProfilesStore(payload),
        agentDir,
        GOOGLE_PLAN_DEFAULT_PROFILE_ID,
        false,
        action === "compare",
      )
    : await restoreOAuthProfileCredential(
        buildCodexAuthProfilesStore(payload),
        agentDir,
        OPENAI_CODEX_DEFAULT_PROFILE_ID,
        true,
        action === "compare",
      );
  if (!restoredProfile) {
    log(`byosub: ${item.agentId} expired credential preserved — no fresh replacement generation`);
    return "skipped";
  }
  log(`byosub: restored ${item.provider} credential for ${item.agentId}`);
  return "restored";
}

async function restoreSingleByosubItem(opts: {
  item: ByosubRestorePlanItem;
  fetchSecret: (secretName: string) => Promise<string>;
  log: (m: string) => void;
  claudeCliNativeHomeDir?: string;
}): Promise<"restored" | "skipped"> {
  const { item, fetchSecret, log, claudeCliNativeHomeDir } = opts;
  const agentDir = codexAgentDir(item.openclawDir, item.agentId);
  if (item.provider !== "anthropic") {
    return restoreRotatingOAuthItem({ item, agentDir, fetchSecret, log });
  }
  const payload = await fetchSecret(item.secretName);
  const { nativeRestored } = await restoreClaudeCliCredential({
    agentDir,
    payload,
    ...(claudeCliNativeHomeDir ? { nativeHomeDir: claudeCliNativeHomeDir } : {}),
  });
  log(
    `byosub: restored claude-cli credential for ${item.agentId}${
      nativeRestored ? " (native Claude CLI credential restored)" : ""
    }`,
  );
  return "restored";
}

export async function restoreByosubCredentials(opts: {
  plan: ByosubRestorePlanItem[];
  fetchSecret: (secretName: string) => Promise<string>;
  logFn?: (m: string) => void;
  claudeCliNativeHomeDir?: string;
}): Promise<{ restored: number; failed: number; skipped: number }> {
  const log = opts.logFn ?? (() => {});
  let restored = 0;
  let failed = 0;
  let skipped = 0;
  for (const item of opts.plan) {
    try {
      const outcome = await restoreSingleByosubItem({
        item,
        fetchSecret: opts.fetchSecret,
        log,
        claudeCliNativeHomeDir: opts.claudeCliNativeHomeDir,
      });
      if (outcome === "skipped") skipped++;
      else restored++;
    } catch (e) {
      failed++;
      log(
        `byosub: WARN failed to restore ${item.agentId} (${item.secretName}) — ${(e as Error).message}`,
      );
    }
  }
  return { restored, failed, skipped };
}

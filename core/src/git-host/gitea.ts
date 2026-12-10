import { createHash, randomBytes } from "node:crypto";

import { PROJECT_AGENT_REPO } from "@octogee/shared/types/project";

import {
  GATEWAY_KEY_TITLE,
  gatewayKeyTitle as ownerGatewayKeyTitle,
  giteaGatewayUsername,
  giteaUsername,
  isManagedGatewayKeyTitle,
  publicKeyIdentity,
  projectRepoName,
  systemConfigRepoName,
  workspaceGiteaOrg,
  workspaceRepoName,
} from "../gitea-naming.js";
import { placeholderEmail } from "../placeholder-email.js";
import { GITEA_PAGE_SIZE, createGiteaKeyAdminClient, runGiteaKeySweep } from "./gitea-key-sweep.js";
import type { GitHostNaming, GitRepoRef, GitRepoRole, ManagedGitHost } from "./types.js";

export interface GiteaGitHostConfig {
  apiBaseUrl: string;
  token: () => string;
  adminBasicAuth?: () => { username: string; password: string } | null;
  fetch?: typeof fetch;
  log?: (message: string) => void;
}

export interface GiteaHttpToken {
  readonly username: string;
  readonly token: string;
  readonly authorizationHeader: string;
  readonly remoteBaseUrl: string;
  readonly expiresAt: number;
  readonly scopes?: readonly string[];
}

export interface IssueGiteaHttpTokenOptions {
  readonly gatewayId: string;
  readonly ttlMs?: number;
  readonly scopes?: readonly string[];
  readonly now?: number;
  readonly signal?: AbortSignal;
}

export interface GiteaGitHost extends ManagedGitHost {
  readonly provider: "gitea";
  primaryKey(workspaceSlug: string): Promise<string | null>;
  issueHttpToken(workspaceSlug: string, opts: IssueGiteaHttpTokenOptions): Promise<GiteaHttpToken>;
}

const BUILDERS_TEAM = "builders";

interface AdminResponse {
  status: number;
  json: unknown;
}

interface GiteaPublicKey {
  id?: number;
  title?: string;
  key?: string;
}

type ManagedGatewayKey = GiteaPublicKey & { key: string; title: string };

interface RepoCreation {
  op: string;
  body: Record<string, unknown>;
}

export const giteaNaming: GitHostNaming = {
  owner: workspaceGiteaOrg,
  repo(role) {
    switch (role.kind) {
      case "workspace":
        return workspaceRepoName();
      case "system-config":
        return systemConfigRepoName();
      case "project-coaches":
        return PROJECT_AGENT_REPO;
      case "project":
        return projectRepoName(role.projectSlug);
    }
  },
};

function repoCreation(workspaceSlug: string, role: GitRepoRole): RepoCreation {
  switch (role.kind) {
    case "workspace":
      return {
        op: "create-workspace-repo",
        body: {
          name: giteaNaming.repo(role),
          private: true,
          description: `Octogee workspace for ${workspaceSlug}`,
          auto_init: false,
        },
      };
    case "system-config":
      return {
        op: "create-system-config-repo",
        body: {
          name: giteaNaming.repo(role),
          private: true,
          description: `Octogee gateway system config for ${workspaceSlug}`,
          auto_init: false,
        },
      };
    case "project-coaches":
      return {
        op: "create-project-coach-repo",
        body: {
          name: giteaNaming.repo(role),
          private: true,
          default_branch: "main",
          description: `Octogee project agents for ${workspaceSlug}`,
          auto_init: false,
        },
      };
    case "project":
      return {
        op: "create-project-repo",
        body: {
          name: giteaNaming.repo(role),
          private: true,
          description: `Octogee project: ${role.projectSlug} for ${workspaceSlug}`,
          auto_init: false,
        },
      };
  }
}

function publicKeysMatch(left: unknown, right: string): boolean {
  return typeof left === "string" && publicKeyIdentity(left) === publicKeyIdentity(right);
}

function gatewayKeyTitle(pubKey: string, keyOwnerId?: string): string {
  return ownerGatewayKeyTitle(keyOwnerId ?? publicKeyIdentity(pubKey));
}

function isManagedGatewayKey(key: GiteaPublicKey): key is ManagedGatewayKey {
  return (
    typeof key.key === "string" &&
    typeof key.title === "string" &&
    isManagedGatewayKeyTitle(key.title)
  );
}

function ok(status: number, also: number[] = []): boolean {
  return (status >= 200 && status < 300) || also.includes(status);
}

function fail(op: string, { status, json }: AdminResponse): never {
  const message =
    json && typeof json === "object" && "message" in json
      ? String((json as { message: unknown }).message)
      : "";
  throw new Error(`gitea-admin ${op} failed: ${status} ${message.slice(0, 200)}`);
}

interface GiteaAdmin {
  readonly config: GiteaGitHostConfig;
  log(message: string): void;
  send(method: string, path: string, body?: unknown, signal?: AbortSignal, extraHeaders?: Record<string, string>): Promise<Response>;
  request(method: string, path: string, body?: unknown, signal?: AbortSignal, extraHeaders?: Record<string, string>): Promise<AdminResponse>;
}

function pinnedHostOf(apiBaseUrl: string): string {
  try {
    return new URL(apiBaseUrl).host;
  } catch {
    return "";
  }
}

function assertPinnedHost(url: string, pinnedHost: string): void {
  let host: string;
  try {
    host = new URL(url).host;
  } catch {
    throw new Error(`Invalid Gitea URL: ${url}`);
  }
  if (!pinnedHost || host !== pinnedHost) {
    throw new Error(`Refusing off-Gitea fetch: ${host} !== ${pinnedHost}`);
  }
}

function createGiteaAdmin(config: GiteaGitHostConfig): GiteaAdmin {
  const fetchImpl: typeof fetch = (input, init) => (config.fetch ?? fetch)(input, init);
  const pinnedHost = pinnedHostOf(config.apiBaseUrl);

  async function send(
    method: string,
    path: string,
    body?: unknown,
    signal?: AbortSignal,
    extraHeaders?: Record<string, string>,
  ): Promise<Response> {
    const url = `${config.apiBaseUrl}${path}`;
    assertPinnedHost(url, pinnedHost);
    return fetchImpl(url, {
      method,
      headers: {
        Authorization: `token ${config.token()}`,
        Accept: "application/json",
        ...(body ? { "Content-Type": "application/json" } : {}),
        ...(extraHeaders ?? {}),
      },
      ...(body ? { body: JSON.stringify(body) } : {}),
      ...(signal ? { signal } : {}),
    });
  }

  return {
    config,
    log: config.log ?? (() => undefined),
    send,
    async request(method, path, body, signal, extraHeaders) {
      const resp = await send(method, path, body, signal, extraHeaders);
      const json =
        resp.status === 204 || resp.status === 304 ? null : await resp.json().catch(() => null);
      return { status: resp.status, json };
    },
  };
}

async function tolerantDelete(
  api: GiteaAdmin,
  path: string,
  label: string,
  operation: string,
): Promise<void> {
  const resp = await api.send("DELETE", path);
  if (resp.ok || resp.status === 404) {
    api.log(`[gitea] ${label} deleted (or already gone)`);
    return;
  }
  const body = await resp.text().catch(() => "");
  throw new Error(`gitea ${operation} failed: ${resp.status} ${body.slice(0, 200)}`);
}

async function readUserKeys(api: GiteaAdmin, username: string, signal?: AbortSignal): Promise<GiteaPublicKey[]> {
  const keys: GiteaPublicKey[] = [];
  for (let page = 1; ; page += 1) {
    const response = await api.request(
      "GET",
      `/users/${username}/keys?limit=${GITEA_PAGE_SIZE}&page=${page}`,
      undefined,
      signal,
    );
    if (page === 1 && response.status === 404) return [];
    if (!ok(response.status)) fail("list-keys", response);
    if (!Array.isArray(response.json)) {
      throw new Error(`gitea-admin list-keys failed: ${response.status} invalid response`);
    }
    const pageKeys = response.json as GiteaPublicKey[];
    keys.push(...pageKeys);
    if (pageKeys.length < GITEA_PAGE_SIZE) return keys;
  }
}

async function hasManagedKey(
  api: GiteaAdmin,
  username: string,
  pubKey: string,
  title?: string,
  signal?: AbortSignal,
): Promise<boolean> {
  return (await readUserKeys(api, username, signal)).some(
    (key) =>
      isManagedGatewayKey(key) &&
      (title === undefined || key.title === title) &&
      publicKeysMatch(key.key, pubKey),
  );
}

async function registerUserKey(
  api: GiteaAdmin,
  username: string,
  pubKey: string,
  { title, requireTitle }: { title: string; requireTitle: boolean },
): Promise<void> {
  const registered = await api.request("POST", `/admin/users/${username}/keys`, {
    title,
    key: pubKey,
  });
  if (ok(registered.status)) return;
  if (registered.status === 422 && await hasManagedKey(api, username, pubKey, requireTitle ? title : undefined)) return;
  fail("register-key", registered);
}

async function deleteUserKey(api: GiteaAdmin, username: string, key: GiteaPublicKey): Promise<boolean> {
  if (typeof key.id !== "number") {
    throw new Error("gitea-admin delete-key failed: registered key is missing its id");
  }
  const deleted = await api.request("DELETE", `/admin/users/${username}/keys/${key.id}`);
  if (deleted.status === 404) return false;
  if (!ok(deleted.status)) fail("delete-key", deleted);
  return true;
}

async function restoreUserKeys(
  api: GiteaAdmin,
  username: string,
  keys: readonly ManagedGatewayKey[],
): Promise<void> {
  const failures: unknown[] = [];
  for (const key of keys) {
    try {
      const restored = await api.request("POST", `/admin/users/${username}/keys`, {
        title: key.title,
        key: key.key,
      });
      if (ok(restored.status)) continue;
      if (restored.status === 422 && await hasManagedKey(api, username, key.key, key.title)) continue;
      fail("restore-key", restored);
    } catch (error) {
      failures.push(error);
    }
  }
  if (failures.length > 0) {
    throw new AggregateError(failures, "gitea-admin predecessor key restoration failed");
  }
}

async function ensureBuildersTeam(api: GiteaAdmin, slug: string, signal?: AbortSignal): Promise<number> {
  const created = await api.request("POST", `/orgs/${slug}/teams`, {
    name: BUILDERS_TEAM,
    permission: "write",
    includes_all_repositories: true,
    can_create_org_repo: false,
    units: ["repo.code", "repo.issues", "repo.pulls", "repo.releases", "repo.wiki"],
  }, signal);
  if (ok(created.status)) {
    return (created.json as { id: number }).id;
  }
  if (created.status !== 422) fail("create-team", created);

  const list = await api.request("GET", `/orgs/${slug}/teams`, undefined, signal);
  if (!ok(list.status)) fail("list-teams", list);
  const existing = (list.json as Array<{ id: number; name: string }>).find(
    (t) => t.name === BUILDERS_TEAM,
  );
  if (!existing) {
    throw new Error(`gitea-admin: '${BUILDERS_TEAM}' team missing after 422 for ${slug}`);
  }
  return existing.id;
}

async function findOrEnsureBuildersTeam(api: GiteaAdmin, slug: string, signal?: AbortSignal): Promise<number> {
  const list = await api.request("GET", `/orgs/${slug}/teams`, undefined, signal);
  if (!ok(list.status)) fail("list-teams", list);
  const existing = Array.isArray(list.json)
    ? (list.json as Array<{ id: number; name: string }>).find((t) => t.name === BUILDERS_TEAM)
    : undefined;
  if (existing) return existing.id;
  return ensureBuildersTeam(api, slug, signal);
}

interface EnsureGatewayUserResult {
  existingUser: GiteaUserRecord | null;
  conflict: boolean;
}

async function createGatewayUserIfMissing(
  api: GiteaAdmin,
  workspaceSlug: string,
  signal?: AbortSignal,
): Promise<EnsureGatewayUserResult> {
  const gatewayUser = giteaGatewayUsername(workspaceSlug);
  const existing = await api.request("GET", `/users/${gatewayUser}`, undefined, signal);
  if (ok(existing.status)) {
    return { existingUser: (existing.json as GiteaUserRecord | null) ?? {}, conflict: false };
  }
  if (existing.status !== 404) fail("check-gateway-user", existing);

  const created = await api.request("POST", "/admin/users", {
    username: gatewayUser,
    email: placeholderEmail(gatewayUser),
    password: randomBytes(32).toString("hex"),
    must_change_password: false,
    visibility: "private",
  }, signal);
  if (!ok(created.status, [409, 422])) fail("create-gateway-user", created);
  return {
    existingUser: null,
    conflict: created.status === 409 || created.status === 422,
  };
}

function keysReplacedByOwner(
  existing: readonly GiteaPublicKey[],
  requestedKeyMatches: readonly ManagedGatewayKey[],
  requestedTitle: string,
): ManagedGatewayKey[] {
  const staleOwnedKeys = existing.filter(
    (item): item is ManagedGatewayKey =>
      isManagedGatewayKey(item) &&
      item.title === requestedTitle &&
      !requestedKeyMatches.includes(item),
  );
  return [...requestedKeyMatches, ...staleOwnedKeys];
}

async function registerGatewayKey(
  api: GiteaAdmin,
  workspaceSlug: string,
  pubKey: string,
  keyOwnerId: string | undefined,
  takesHeldKey: boolean,
): Promise<void> {
  const username = giteaUsername(workspaceSlug);
  const created = await api.request("POST", "/admin/users", {
    username,
    email: placeholderEmail(workspaceSlug),
    password: randomBytes(32).toString("hex"),
    must_change_password: false,
    visibility: "private",
  });
  if (!ok(created.status, [409, 422])) fail("create-user", created);

  const existing = await readUserKeys(api, username);
  const requestedTitle = gatewayKeyTitle(pubKey, keyOwnerId);
  const requestedKeyMatches = existing.filter(
    (key): key is ManagedGatewayKey =>
      isManagedGatewayKey(key) && publicKeysMatch(key.key, pubKey),
  );
  const claimsHeldKey = keyOwnerId !== undefined && takesHeldKey;
  if (
    requestedKeyMatches.some(
      (key) => !claimsHeldKey || key.title === requestedTitle,
    )
  ) {
    return;
  }

  const keysToReplace =
    keyOwnerId === undefined ? [] : keysReplacedByOwner(existing, requestedKeyMatches, requestedTitle);

  const removed: ManagedGatewayKey[] = [];
  try {
    for (const key of keysToReplace) {
      if (await deleteUserKey(api, username, key)) removed.push(key);
    }
    await registerUserKey(api, username, pubKey, {
      title: requestedTitle,
      requireTitle: claimsHeldKey,
    });
  } catch (error) {
    if (
      await hasManagedKey(
        api,
        username,
        pubKey,
        claimsHeldKey ? requestedTitle : undefined,
      ).catch(() => false)
    ) return;
    if (removed.length === 0) throw error;
    try {
      await restoreUserKeys(api, username, removed);
    } catch (restoreError) {
      throw new AggregateError(
        [error, restoreError],
        "gitea-admin key ownership transfer failed and predecessor key restoration failed",
      );
    }
    throw error;
  }
}

async function releaseGatewayKey(
  api: GiteaAdmin,
  workspaceSlug: string,
  pubKey: string,
  keyOwnerId?: string,
): Promise<void> {
  const username = giteaUsername(workspaceSlug);
  const ownerTitle = keyOwnerId === undefined ? null : gatewayKeyTitle(pubKey, keyOwnerId);
  const matching = (await readUserKeys(api, username)).filter(
    (key) => isManagedGatewayKey(key) &&
      publicKeysMatch(key.key, pubKey) &&
      (ownerTitle === null || key.title === ownerTitle),
  );
  for (const key of matching) {
    await deleteUserKey(api, username, key);
  }
}

async function ensureWorkspaceOwner(api: GiteaAdmin, workspaceSlug: string): Promise<void> {
  const org = await api.request("POST", "/orgs", { username: workspaceSlug, visibility: "private" });
  if (!ok(org.status, [422])) fail("create-org", org);

  const teamId = await ensureBuildersTeam(api, workspaceSlug);

  const member = await api.request("PUT", `/teams/${teamId}/members/${giteaUsername(workspaceSlug)}`);
  if (!ok(member.status, [204])) fail("add-member", member);

  await createGatewayUserIfMissing(api, workspaceSlug);
  const gatewayMember = await api.request("PUT", `/teams/${teamId}/members/${giteaGatewayUsername(workspaceSlug)}`);
  if (!ok(gatewayMember.status, [204])) fail("add-gateway-member", gatewayMember);
}

async function setRepoArchived(api: GiteaAdmin, ref: GitRepoRef, archived: boolean): Promise<void> {
  const resp = await api.request("PATCH", `/repos/${ref.owner}/${ref.repo}`, { archived });
  if (!ok(resp.status, [404])) fail(archived ? "archive-repo" : "restore-repo", resp);
}

async function deleteRepo(api: GiteaAdmin, ref: GitRepoRef): Promise<void> {
  await tolerantDelete(
    api,
    `/repos/${ref.owner}/${ref.repo}`,
    `repo ${ref.owner}/${ref.repo}`,
    `deleteRepo ${ref.owner}/${ref.repo}`,
  );
}

async function eraseWorkspaceOwner(
  api: GiteaAdmin,
  workspaceSlug: string,
  repos: readonly string[],
): Promise<void> {
  const owner = giteaNaming.owner(workspaceSlug);
  for (const repo of repos) {
    await deleteRepo(api, { owner, repo });
  }
  await tolerantDelete(api, `/orgs/${owner}`, `org ${owner}`, `deleteOrg ${owner}`);
  const username = giteaUsername(workspaceSlug);
  await tolerantDelete(api, `/admin/users/${username}`, `user ${username}`, `deleteGiteaUser ${username}`);
  const gatewayUser = giteaGatewayUsername(workspaceSlug);
  await tolerantDelete(api, `/admin/users/${gatewayUser}`, `user ${gatewayUser}`, `deleteGiteaUser ${gatewayUser}`);
}

async function blockGiteaUserSignIn(api: GiteaAdmin, username: string): Promise<void> {
  const updated = await api.request("PATCH", `/admin/users/${username}`, {
    login_name: username,
    source_id: 0,
    prohibit_login: true,
  });
  if (updated.status === 404) {
    api.log(`[gitea] user ${username} is gone, so it cannot sign in`);
    return;
  }
  if (!ok(updated.status)) fail("block-sign-in", updated);
  api.log(`[gitea] user ${username} prohibited from signing in`);
}

async function blockGiteaSignIn(api: GiteaAdmin, workspaceSlug: string): Promise<void> {
  await blockGiteaUserSignIn(api, giteaUsername(workspaceSlug));
  await blockGiteaUserSignIn(api, giteaGatewayUsername(workspaceSlug));
}

const DEFAULT_HTTP_TOKEN_TTL_MS = 5 * 60_000;
const MIN_HTTP_TOKEN_TTL_MS = 30_000;
const MAX_HTTP_TOKEN_TTL_MS = 15 * 60_000;
const SAFE_GATEWAY_ID_RE = /^[A-Za-z0-9._-]{1,128}$/u;
const MANAGED_HTTP_TOKEN_EXPIRY_RE = /^octogee-http-[a-z0-9]+-exp-(\d+)-[a-f0-9]+$/u;

const MAX_HTTP_TOKEN_PAGES = 100;

interface GiteaAccessTokenRecord {
  id?: number;
  name?: string;
  sha1?: string;
}

interface GiteaUserRecord {
  prohibit_login?: boolean;
}

function basicAuthHeader(username: string, password: string): string {
  const encoded = Buffer.from(`${username}:${password}`, "utf8").toString("base64");
  return `Basic ${encoded}`;
}

function clampHttpTokenTtl(ttlMs: number | undefined): number {
  if (ttlMs === undefined || !Number.isFinite(ttlMs)) return DEFAULT_HTTP_TOKEN_TTL_MS;
  return Math.min(Math.max(Math.round(ttlMs), MIN_HTTP_TOKEN_TTL_MS), MAX_HTTP_TOKEN_TTL_MS);
}

async function assertUserEligibleForHttpToken(
  api: GiteaAdmin,
  username: string,
  signal?: AbortSignal,
): Promise<void> {
  const userResp = await api.request("GET", `/users/${username}`, undefined, signal);
  if (!ok(userResp.status)) fail("check-http-token-user", userResp);
  if ((userResp.json as GiteaUserRecord | null)?.prohibit_login === true) {
    throw new Error(`gitea-admin issue-http-token refused: user ${username} is prohibited from signing in`);
  }
}

function resolveTokenEndpointBasicAuth(api: GiteaAdmin): Record<string, string> {
  const adminCreds = api.config.adminBasicAuth?.();
  if (!adminCreds || adminCreds.username.length === 0 || adminCreds.password.length === 0) {
    throw new Error(
      "gitea-admin issue-http-token refused: adminBasicAuth (GITEA_ADMIN_USER / GITEA_ADMIN_PASSWORD) is not configured",
    );
  }
  return { Authorization: basicAuthHeader(adminCreds.username, adminCreds.password) };
}

async function pruneExpiredManagedHttpTokens(
  api: GiteaAdmin,
  username: string,
  now: number,
  authHeaders: Record<string, string>,
  signal?: AbortSignal,
): Promise<boolean> {
  for (let page = 1; page <= MAX_HTTP_TOKEN_PAGES; page += 1) {
    const listed = await api.request(
      "GET",
      `/users/${username}/tokens?limit=${GITEA_PAGE_SIZE}&page=${page}`,
      undefined,
      signal,
      authHeaders,
    );
    if (listed.status === 401) return false;
    if (!ok(listed.status) || !Array.isArray(listed.json)) return true;
    const records = listed.json as GiteaAccessTokenRecord[];
    for (const record of records) {
      if (typeof record.id !== "number" || typeof record.name !== "string") continue;
      const match = MANAGED_HTTP_TOKEN_EXPIRY_RE.exec(record.name);
      if (!match) continue;
      const expiry = Number(match[1]);
      if (Number.isFinite(expiry) && expiry <= now) {
        await api.request("DELETE", `/users/${username}/tokens/${record.id}`, undefined, signal, authHeaders).catch(() => undefined);
      }
    }
    if (records.length < GITEA_PAGE_SIZE) break;
  }
  return true;
}

async function ensureGatewayUserInBuildersTeam(
  api: GiteaAdmin,
  workspaceSlug: string,
  gatewayUser: string,
  signal?: AbortSignal,
): Promise<void> {
  const teamId = await findOrEnsureBuildersTeam(api, workspaceSlug, signal);
  const member = await api.request("PUT", `/teams/${teamId}/members/${gatewayUser}`, undefined, signal);
  if (!ok(member.status, [204])) fail("add-gateway-member", member);
}

async function ensureGatewayUserEligibleForHttpToken(
  api: GiteaAdmin,
  workspaceSlug: string,
  signal?: AbortSignal,
): Promise<string> {
  await assertUserEligibleForHttpToken(api, giteaUsername(workspaceSlug), signal);

  const gatewayUser = giteaGatewayUsername(workspaceSlug);
  const ensured = await createGatewayUserIfMissing(api, workspaceSlug, signal);
  if (ensured.existingUser !== null) {
    if (ensured.existingUser.prohibit_login === true) {
      throw new Error(`gitea-admin issue-http-token refused: user ${gatewayUser} is prohibited from signing in`);
    }
    const memberCheck = await api.request("GET", `/orgs/${workspaceSlug}/members/${gatewayUser}`, undefined, signal);
    if (memberCheck.status === 404) {
      await ensureGatewayUserInBuildersTeam(api, workspaceSlug, gatewayUser, signal);
    } else if (!ok(memberCheck.status, [204])) {
      fail("check-gateway-member", memberCheck);
    }
    return gatewayUser;
  }

  if (ensured.conflict) {
    await assertUserEligibleForHttpToken(api, gatewayUser, signal);
  }
  await ensureGatewayUserInBuildersTeam(api, workspaceSlug, gatewayUser, signal);
  return gatewayUser;
}

async function issueWorkspaceHttpToken(
  api: GiteaAdmin,
  workspaceSlug: string,
  opts: IssueGiteaHttpTokenOptions,
): Promise<GiteaHttpToken> {
  if (!SAFE_GATEWAY_ID_RE.test(opts.gatewayId) || opts.gatewayId === "." || opts.gatewayId === "..") {
    throw new Error(`Invalid gatewayId for Gitea HTTP token issuance: ${opts.gatewayId}`);
  }
  const authHeaders = resolveTokenEndpointBasicAuth(api);
  const now = opts.now ?? Date.now();
  const expiresAt = now + clampHttpTokenTtl(opts.ttlMs);
  const gwHash = createHash("sha256").update(opts.gatewayId).digest("hex").slice(0, 12);
  const nonce = randomBytes(4).toString("hex");
  const tokenName = `octogee-http-${gwHash}-exp-${expiresAt}-${nonce}`;
  const scopes = opts.scopes && opts.scopes.length > 0 ? [...opts.scopes] : ["write:repository"];

  const username = await ensureGatewayUserEligibleForHttpToken(api, workspaceSlug, opts.signal);

  const pruned = await pruneExpiredManagedHttpTokens(api, username, now, authHeaders, opts.signal);
  if (!pruned) {
    fail("issue-http-token", { status: 401, json: { message: "token endpoint unauthorized" } });
  }
  const created = await api.request(
    "POST",
    `/users/${username}/tokens`,
    { name: tokenName, scopes },
    opts.signal,
    authHeaders,
  );
  if (!ok(created.status)) fail("issue-http-token", created);
  const sha1 = (created.json as GiteaAccessTokenRecord | null)?.sha1;
  if (typeof sha1 !== "string" || sha1.length === 0) {
    throw new Error("gitea-admin issue-http-token failed: response missing sha1");
  }
  return {
    username,
    token: sha1,
    authorizationHeader: basicAuthHeader(username, sha1),
    remoteBaseUrl: new URL(api.config.apiBaseUrl).origin,
    expiresAt,
    scopes: [...scopes],
  };
}

export function createGiteaGitHost(config: GiteaGitHostConfig): GiteaGitHost {
  const api = createGiteaAdmin(config);

  return {
    kind: "managed",
    provider: "gitea",
    naming: giteaNaming,

    registerKey: (workspaceSlug, pubKey, keyOwnerId) =>
      registerGatewayKey(api, workspaceSlug, pubKey, keyOwnerId, true),

    registerKeyUnlessHeld: (workspaceSlug, pubKey, keyOwnerId) =>
      registerGatewayKey(api, workspaceSlug, pubKey, keyOwnerId, false),

    holdsKey: (workspaceSlug, pubKey, keyOwnerId, signal) =>
      hasManagedKey(api, giteaUsername(workspaceSlug), pubKey, gatewayKeyTitle(pubKey, keyOwnerId), signal),

    async listKeys(workspaceSlug) {
      return (await readUserKeys(api, giteaUsername(workspaceSlug)))
        .filter(isManagedGatewayKey)
        .map((key) => key.key.trim());
    },

    async primaryKey(workspaceSlug) {
      const managedKeys = (await readUserKeys(api, giteaUsername(workspaceSlug))).filter(isManagedGatewayKey);
      const legacyKey = managedKeys.find((key) => key.title === GATEWAY_KEY_TITLE);
      return (legacyKey ?? managedKeys[0])?.key?.trim() ?? null;
    },

    releaseKey: (workspaceSlug, pubKey, keyOwnerId) =>
      releaseGatewayKey(api, workspaceSlug, pubKey, keyOwnerId),

    sweepKeys(input, state) {
      const gitea = createGiteaKeyAdminClient({
        apiUrl: config.apiBaseUrl,
        token: config.token(),
        fetchImpl: config.fetch,
      });
      return runGiteaKeySweep({ ...input, gitea }, state);
    },

    ensureOwner: (workspaceSlug) => ensureWorkspaceOwner(api, workspaceSlug),

    async ensureRepo(workspaceSlug, role) {
      const { op, body } = repoCreation(workspaceSlug, role);
      const resp = await api.request("POST", `/orgs/${giteaNaming.owner(workspaceSlug)}/repos`, body);
      if (!ok(resp.status, [409])) fail(op, resp);
    },

    async repoExists(ref) {
      const resp = await api.request("GET", `/repos/${ref.owner}/${ref.repo}`);
      if (resp.status === 404) return false;
      if (!ok(resp.status)) fail("repo-exists", resp);
      return true;
    },

    archiveRepo: (ref) => setRepoArchived(api, ref, true),
    restoreRepo: (ref) => setRepoArchived(api, ref, false),
    deleteRepo: (ref) => deleteRepo(api, ref),
    eraseOwner: (workspaceSlug, repos) => eraseWorkspaceOwner(api, workspaceSlug, repos),

    async setUserPassword(workspaceSlug, password) {
      const username = giteaUsername(workspaceSlug);
      const updated = await api.request("PATCH", `/admin/users/${username}`, {
        login_name: username,
        source_id: 0,
        password,
        must_change_password: true,
      });
      if (!ok(updated.status)) fail("set-password", updated);
      return username;
    },

    blockSignIn: (workspaceSlug) => blockGiteaSignIn(api, workspaceSlug),

    issueHttpToken: (workspaceSlug, opts) => issueWorkspaceHttpToken(api, workspaceSlug, opts),
  };
}

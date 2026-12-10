import { AsyncLocalStorage } from "node:async_hooks";
import { execFileSync } from "node:child_process";

import type { GitRepoRole, ManagedGitHost } from "@octogee/core/git-host";
import { isValidUsername } from "@octogee/shared/types/identity";
import { MIGRATION_QUIESCE_TIMEOUT_MS } from "@octogee/shared/types/fleet-controller";

import {
  DEFAULT_PROJECTED_API_TOKEN_PATH,
  K8S_SA_TOKEN_HEADER,
} from "@octogee/core/internal-fetch";
import { internalFetch } from "./internal-fetch.js";

export interface GiteaHttpToken {
  readonly username: string;
  readonly token: string;
  readonly authorizationHeader: string;
  readonly remoteBaseUrl: string;
  readonly expiresAt: number;
  readonly scopes?: readonly string[];
}

export type BrokeredGitHost = Pick<
  ManagedGitHost,
  "registerKey" | "listKeys" | "releaseKey" | "ensureOwner" | "ensureRepo" | "repoExists" | "archiveRepo"
> & {
  issueHttpToken(slug: string): Promise<GiteaHttpToken>;
  ensureHttpToken?: (slug: string, opts?: { forceRefresh?: boolean; requireWrite?: boolean; now?: number }) => Promise<GiteaHttpToken>;
  ensureHttpTokenSync?: (slug: string, opts?: { forceRefresh?: boolean; requireWrite?: boolean; now?: number; timeoutMs?: number }) => GiteaHttpToken | null;
  cachedHttpToken?: (slug: string, now?: number) => GiteaHttpToken | null;
  seedHttpToken?: (slug: string, token: GiteaHttpToken) => void;
  clearCachedHttpToken?: (slug: string) => void;
};

export const SERVICE_HELD_KEY_WAIT_MS = MIGRATION_QUIESCE_TIMEOUT_MS / 2;
const HTTP_TOKEN_REFRESH_MARGIN_MS = 30_000;
const HTTP_TOKEN_MIN_REMAINING_MS = 5_000;

export class KeyRegistrationRefused extends Error {
  constructor(message: string, readonly reason: string) {
    super(message);
    this.name = "KeyRegistrationRefused";
  }
}

interface ResyncRegistration {
  beforeEachSend: () => void;
}

const resyncRegistration = new AsyncLocalStorage<ResyncRegistration>();

export function withResyncRegistration<T>(beforeEachSend: () => void, work: () => Promise<T>): Promise<T> {
  return resyncRegistration.run({ beforeEachSend }, work);
}

function baseUrl(): string {
  if (process.env.GITEA_ADMIN_BROKER_URL) return process.env.GITEA_ADMIN_BROKER_URL;
  return process.env.GATEWAY_EDGE_INTERNAL_URL || "http://127.0.0.1:3001";
}

async function postVoid(path: string, body: unknown): Promise<void> {
  const resp = await internalFetch(`${baseUrl()}${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!resp.ok) {
    const text = (await resp.text().catch(() => "")).slice(0, 300);
    throw new Error(`gitea-broker POST ${path} → ${resp.status} ${text}`);
  }
}

async function getJson(path: string): Promise<unknown> {
  const resp = await internalFetch(`${baseUrl()}${path}`, { method: "GET" });
  if (!resp.ok) {
    const text = (await resp.text().catch(() => "")).slice(0, 300);
    throw new Error(`gitea-broker GET ${path} → ${resp.status} ${text}`);
  }
  return resp.json();
}

const SAFE_AUTH_HEADER_RE = /^(?:Basic|Bearer) \S+$/u;
const SYNC_HTTP_TOKEN_TIMEOUT_MS = 5_000;

function hasAsciiControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

function isNonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.length > 0;
}

const SYNC_HTTP_TOKEN_FETCH_SCRIPT = `
import { readFileSync } from "node:fs";
const url = process.env.OCTOGEE_SYNC_GITEA_TOKEN_URL;
const slug = process.env.OCTOGEE_SYNC_GITEA_TOKEN_SLUG;
const timeoutMs = Number(process.env.OCTOGEE_SYNC_GITEA_TOKEN_TIMEOUT_MS || "5000");
const tokenPath = process.env.OCTOGEE_API_SA_TOKEN_PATH || "${DEFAULT_PROJECTED_API_TOKEN_PATH}";
const headers = { "Content-Type": "application/json" };
try {
  const sa = readFileSync(tokenPath, "utf8").trim();
  if (sa) headers["${K8S_SA_TOKEN_HEADER}"] = sa;
} catch {}
const internalKey = process.env.INTERNAL_SERVICE_KEY || "";
try {
  const parsed = new URL(url);
  if (internalKey && (parsed.protocol === "http:" || parsed.protocol === "https:") &&
      (parsed.hostname === "127.0.0.1" || parsed.hostname === "localhost" || parsed.hostname === "[::1]")) {
    headers["X-Internal-Service-Key"] = internalKey;
  }
} catch {}
const resp = await fetch(url, {
  method: "POST",
  redirect: "error",
  headers,
  body: JSON.stringify({ slug }),
  signal: AbortSignal.timeout(timeoutMs),
});
if (!resp.ok) {
  process.stderr.write(\`status \${resp.status}\`);
  process.exit(1);
}
process.stdout.write(await resp.text());
`;

function parseOriginOnlyUrl(raw: string): string {
  if (hasAsciiControlChar(raw)) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → remoteBaseUrl contains control characters");
  }
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error("gitea-broker POST /internal/gitea/http-token → invalid remoteBaseUrl");
  }
  if (
    (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
    parsed.username.length > 0 ||
    parsed.password.length > 0 ||
    parsed.pathname !== "/" ||
    parsed.search.length > 0 ||
    parsed.hash.length > 0
  ) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → remoteBaseUrl must be an origin-only http(s) URL");
  }
  return parsed.origin;
}

export function giteaHttpTokenIsReadOnly(token: GiteaHttpToken | null | undefined): boolean {
  if (!token?.scopes || token.scopes.length === 0) return false;
  return !token.scopes.some((scope) => scope === "write:repository" || scope === "all");
}

function parseGiteaTokenScopes(raw: unknown): readonly string[] | undefined {
  if (raw === undefined) return undefined;
  if (!Array.isArray(raw) || raw.some((item) => !isNonEmptyString(item) || hasAsciiControlChar(item))) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → invalid scopes");
  }
  return [...raw];
}

export function parseGiteaHttpToken(value: unknown): GiteaHttpToken {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → malformed response");
  }
  const { username, token, authorizationHeader, remoteBaseUrl, expiresAt, scopes } = value as Record<string, unknown>;
  if (
    !isNonEmptyString(username) ||
    !isNonEmptyString(token) ||
    !isNonEmptyString(authorizationHeader) ||
    !isNonEmptyString(remoteBaseUrl) ||
    typeof expiresAt !== "number" ||
    !Number.isFinite(expiresAt)
  ) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → missing required token fields");
  }
  if (
    hasAsciiControlChar(username) ||
    hasAsciiControlChar(token) ||
    hasAsciiControlChar(authorizationHeader) ||
    !SAFE_AUTH_HEADER_RE.test(authorizationHeader)
  ) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → token field contains forbidden characters");
  }
  const parsedScopes = parseGiteaTokenScopes(scopes);
  return {
    username,
    token,
    authorizationHeader,
    remoteBaseUrl: parseOriginOnlyUrl(remoteBaseUrl),
    expiresAt,
    ...(parsedScopes ? { scopes: parsedScopes } : {}),
  };
}

async function requestHttpToken(slug: string): Promise<GiteaHttpToken> {
  const path = "/internal/gitea/http-token";
  const resp = await internalFetch(`${baseUrl()}${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ slug }),
  });
  if (!resp.ok) {
    const text = (await resp.text().catch(() => "")).slice(0, 300);
    throw new Error(`gitea-broker POST ${path} → ${resp.status} ${text}`);
  }
  return parseGiteaHttpToken(await resp.json());
}

const httpTokenCache = new Map<string, GiteaHttpToken>();
const inFlightHttpTokens = new Map<string, Promise<GiteaHttpToken>>();
const cacheGenerations = new Map<string, number>();

function bumpCacheGeneration(slug: string): void {
  cacheGenerations.set(slug, (cacheGenerations.get(slug) ?? 0) + 1);
}

export function getCachedGiteaHttpToken(slug: string, now = Date.now()): GiteaHttpToken | null {
  const cached = httpTokenCache.get(slug);
  if (!cached) return null;
  if (now >= cached.expiresAt - HTTP_TOKEN_MIN_REMAINING_MS) {
    httpTokenCache.delete(slug);
    return null;
  }
  return cached;
}

export function seedGiteaHttpToken(slug: string, token: GiteaHttpToken): void {
  const validated = parseGiteaHttpToken(token);
  httpTokenCache.set(slug, validated);
}

export function clearCachedGiteaHttpToken(slug: string): void {
  bumpCacheGeneration(slug);
  httpTokenCache.delete(slug);
  inFlightHttpTokens.delete(slug);
}

export function clearAllCachedGiteaHttpTokens(): void {
  for (const slug of new Set([...httpTokenCache.keys(), ...inFlightHttpTokens.keys()])) {
    bumpCacheGeneration(slug);
  }
  httpTokenCache.clear();
  inFlightHttpTokens.clear();
}

async function joinInFlightGiteaHttpToken(
  slug: string,
  existing: Promise<GiteaHttpToken>,
  opts: { forceRefresh?: boolean; requireWrite?: boolean },
): Promise<GiteaHttpToken | null> {
  if (!opts.forceRefresh && !opts.requireWrite) return existing;
  const resolved = await existing.catch(() => null);
  if (!opts.forceRefresh && resolved && !giteaHttpTokenIsReadOnly(resolved)) {
    return resolved;
  }
  const afterExisting = inFlightHttpTokens.get(slug);
  if (!opts.forceRefresh && afterExisting && afterExisting !== existing) {
    return afterExisting;
  }
  return null;
}

async function resolveGiteaHttpToken(
  slug: string,
  issuer: (slug: string) => Promise<GiteaHttpToken>,
  opts: { forceRefresh?: boolean; requireWrite?: boolean; now?: number } = {},
): Promise<GiteaHttpToken> {
  const now = opts.now ?? Date.now();
  if (!opts.forceRefresh) {
    const cached = httpTokenCache.get(slug);
    const needsWriteRefresh = Boolean(opts.requireWrite && giteaHttpTokenIsReadOnly(cached));
    if (cached && !needsWriteRefresh && now < cached.expiresAt - HTTP_TOKEN_REFRESH_MARGIN_MS) {
      return cached;
    }
  }
  const existing = inFlightHttpTokens.get(slug);
  if (existing) {
    const joined = await joinInFlightGiteaHttpToken(slug, existing, opts);
    if (joined) return joined;
  }
  const generation = cacheGenerations.get(slug) ?? 0;
  const pending = issuer(slug)
    .then((issued) => {
      const validated = parseGiteaHttpToken(issued);
      if (inFlightHttpTokens.get(slug) === pending && (cacheGenerations.get(slug) ?? 0) === generation) {
        httpTokenCache.set(slug, validated);
      }
      return validated;
    })
    .finally(() => {
      if (inFlightHttpTokens.get(slug) === pending) {
        inFlightHttpTokens.delete(slug);
      }
    });
  inFlightHttpTokens.set(slug, pending);
  return pending;
}

export async function ensureGiteaHttpToken(
  slug: string,
  opts: { forceRefresh?: boolean; requireWrite?: boolean; now?: number } = {},
): Promise<GiteaHttpToken> {
  return resolveGiteaHttpToken(slug, (s) => brokeredGitHost.issueHttpToken(s), opts);
}

function syncBrokerConfigured(): boolean {
  return Boolean(
    process.env.GITEA_ADMIN_BROKER_URL ||
    process.env.GATEWAY_EDGE_INTERNAL_URL ||
    process.env.KUBERNETES_SERVICE_HOST,
  );
}

export function ensureGiteaHttpTokenSync(
  slug: string,
  opts: { forceRefresh?: boolean; requireWrite?: boolean; now?: number; timeoutMs?: number } = {},
): GiteaHttpToken | null {
  if (!isValidUsername(slug)) return null;
  const now = opts.now ?? Date.now();
  const cached = getCachedGiteaHttpToken(slug, now);
  const needsWriteRefresh = Boolean(opts.requireWrite && giteaHttpTokenIsReadOnly(cached));
  if (!opts.forceRefresh && !needsWriteRefresh && cached && now < cached.expiresAt - HTTP_TOKEN_REFRESH_MARGIN_MS) {
    return cached;
  }
  if (!syncBrokerConfigured()) return cached;
  const timeoutMs = opts.timeoutMs ?? SYNC_HTTP_TOKEN_TIMEOUT_MS;
  try {
    const raw = execFileSync(process.execPath, ["--input-type=module", "-e", SYNC_HTTP_TOKEN_FETCH_SCRIPT], {
      encoding: "utf8",
      timeout: timeoutMs + 1_000,
      stdio: ["ignore", "pipe", "pipe"],
      env: {
        ...process.env,
        OCTOGEE_SYNC_GITEA_TOKEN_URL: `${baseUrl()}/internal/gitea/http-token`,
        OCTOGEE_SYNC_GITEA_TOKEN_SLUG: slug,
        OCTOGEE_SYNC_GITEA_TOKEN_TIMEOUT_MS: String(timeoutMs),
      },
    });
    const issued = parseGiteaHttpToken(JSON.parse(raw));
    httpTokenCache.set(slug, issued);
    return issued;
  } catch {
    return cached;
  }
}

function ensureRepoRequest(slug: string, role: GitRepoRole): { path: string; body: Record<string, string> } {
  switch (role.kind) {
    case "workspace":
      return { path: "/internal/gitea/ensure-workspace-repo", body: { slug } };
    case "system-config":
      return { path: "/internal/gitea/ensure-system-config-repo", body: { slug } };
    case "project-coaches":
      return { path: "/internal/gitea/ensure-project-coach-repo", body: { slug } };
    case "project":
      return { path: "/internal/gitea/ensure-project-repo", body: { slug, projectName: role.projectSlug } };
  }
}

export const brokeredGitHost: BrokeredGitHost = {
  issueHttpToken: requestHttpToken,

  ensureHttpToken(slug, opts) {
    return resolveGiteaHttpToken(slug, (s) => this.issueHttpToken(s), opts);
  },

  ensureHttpTokenSync: ensureGiteaHttpTokenSync,

  cachedHttpToken: getCachedGiteaHttpToken,

  seedHttpToken: seedGiteaHttpToken,

  clearCachedHttpToken: clearCachedGiteaHttpToken,

  registerKey: async () => undefined,

  releaseKey: async () => undefined,

  listKeys: async () => [],

  ensureOwner: (slug) => postVoid("/internal/gitea/ensure-org", { slug }),

  ensureRepo(slug, role) {
    const { path, body } = ensureRepoRequest(slug, role);
    return postVoid(path, body);
  },

  async repoExists({ owner, repo }) {
    const data = (await getJson(
      `/internal/gitea/repo-exists?org=${encodeURIComponent(owner)}&repo=${encodeURIComponent(repo)}`,
    )) as { exists: boolean };
    return data.exists;
  },

  archiveRepo: ({ owner, repo }) => postVoid("/internal/gitea/archive-repo", { org: owner, repo }),
};

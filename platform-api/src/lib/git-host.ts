import { createGiteaGitHost, type GiteaGitHost } from "@octogee/core/git-host";

import { GITEA_URL, getToken } from "@octogee/core/git-host/gitea-client";

export type ScopedGiteaHttpToken = Awaited<ReturnType<GiteaGitHost["issueHttpToken"]>>;

export const GITEA_HTTP_TOKEN_TTL_MS = 5 * 60_000;
export const GITEA_HTTP_TOKEN_REFRESH_MARGIN_MS = 60_000;
const MAX_SCOPED_TOKEN_CACHE_ENTRIES = 4_096;

let host: GiteaGitHost | undefined;

function readAdminBasicAuth(): { username: string; password: string } | null {
  const username = process.env.GITEA_ADMIN_USER?.trim() ?? "";
  const password = process.env.GITEA_ADMIN_PASSWORD ?? "";
  if (!username || !password) return null;
  return { username, password };
}

export function gitHost(): GiteaGitHost {
  host ??= createGiteaGitHost({
    apiBaseUrl: `${GITEA_URL}/api/v1`,
    token: getToken,
    adminBasicAuth: readAdminBasicAuth,
  });
  return host;
}

const tokenCache = new Map<string, ScopedGiteaHttpToken>();
const inFlightTokens = new Map<string, Promise<ScopedGiteaHttpToken>>();

function evictStaleAndOverflowTokens(now: number): void {
  for (const [entryKey, entry] of tokenCache) {
    if (now >= entry.expiresAt - GITEA_HTTP_TOKEN_REFRESH_MARGIN_MS) {
      tokenCache.delete(entryKey);
    }
  }
  while (tokenCache.size >= MAX_SCOPED_TOKEN_CACHE_ENTRIES) {
    const oldestKey = tokenCache.keys().next().value;
    if (oldestKey === undefined) break;
    tokenCache.delete(oldestKey);
  }
}

export async function issueScopedGiteaHttpToken(input: {
  slug: string;
  gatewayId: string;
  scopes?: readonly string[];
  ttlMs?: number;
  now?: number;
  signal?: AbortSignal;
  host?: GiteaGitHost;
}): Promise<ScopedGiteaHttpToken> {
  const normalizedScopes = input.scopes && input.scopes.length > 0
    ? [...input.scopes].sort()
    : ["write:repository"];
  const key = `${input.gatewayId}\0${input.slug}\0${normalizedScopes.join(",")}`;
  const now = input.now ?? Date.now();
  const cached = tokenCache.get(key);
  if (cached && now < cached.expiresAt - GITEA_HTTP_TOKEN_REFRESH_MARGIN_MS) {
    return cached;
  }
  if (cached) tokenCache.delete(key);
  const existing = inFlightTokens.get(key);
  if (existing) return existing;
  const targetHost = input.host ?? gitHost();
  const pending = targetHost.issueHttpToken(input.slug, {
    gatewayId: input.gatewayId,
    scopes: normalizedScopes,
    ttlMs: input.ttlMs ?? GITEA_HTTP_TOKEN_TTL_MS,
    now,
    signal: input.signal,
  }).then((issued) => {
    evictStaleAndOverflowTokens(now);
    tokenCache.set(key, issued);
    return issued;
  }).finally(() => {
    if (inFlightTokens.get(key) === pending) {
      inFlightTokens.delete(key);
    }
  });
  inFlightTokens.set(key, pending);
  return pending;
}

export function clearScopedGiteaHttpTokenCacheForTests(): void {
  tokenCache.clear();
  inFlightTokens.clear();
}

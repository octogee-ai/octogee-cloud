import { createGiteaGitHost, type GiteaGitHost } from "@octogee/core/git-host";

import { GITEA_URL, getToken } from "@octogee/core/git-host/gitea-client";

export type ScopedGiteaHttpToken = Awaited<ReturnType<GiteaGitHost["issueHttpToken"]>>;

export const GITEA_HTTP_TOKEN_TTL_MS = 5 * 60_000;
export const GITEA_HTTP_TOKEN_REFRESH_MARGIN_MS = 60_000;

let host: GiteaGitHost | undefined;

export function gitHost(): GiteaGitHost {
  host ??= createGiteaGitHost({
    apiBaseUrl: `${GITEA_URL}/api/v1`,
    token: getToken,
  });
  return host;
}

const tokenCache = new Map<string, ScopedGiteaHttpToken>();
const inFlightTokens = new Map<string, Promise<ScopedGiteaHttpToken>>();

export async function issueScopedGiteaHttpToken(input: {
  slug: string;
  gatewayId: string;
  ttlMs?: number;
  now?: number;
  signal?: AbortSignal;
  host?: GiteaGitHost;
}): Promise<ScopedGiteaHttpToken> {
  const key = `${input.gatewayId}\0${input.slug}`;
  const now = input.now ?? Date.now();
  const cached = tokenCache.get(key);
  if (cached && now < cached.expiresAt - GITEA_HTTP_TOKEN_REFRESH_MARGIN_MS) {
    return cached;
  }
  const existing = inFlightTokens.get(key);
  if (existing) return existing;
  const targetHost = input.host ?? gitHost();
  const pending = targetHost.issueHttpToken(input.slug, {
    gatewayId: input.gatewayId,
    ttlMs: input.ttlMs ?? GITEA_HTTP_TOKEN_TTL_MS,
    now,
    signal: input.signal,
  }).then((issued) => {
    tokenCache.set(key, issued);
    return issued;
  }).finally(() => {
    inFlightTokens.delete(key);
  });
  inFlightTokens.set(key, pending);
  return pending;
}

export function clearScopedGiteaHttpTokenCacheForTests(): void {
  tokenCache.clear();
  inFlightTokens.clear();
}

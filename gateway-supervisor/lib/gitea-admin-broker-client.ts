import { AsyncLocalStorage } from "node:async_hooks";

import type { GitRepoRole, ManagedGitHost } from "@octogee/core/git-host";
import { MIGRATION_QUIESCE_TIMEOUT_MS } from "@octogee/shared/types/fleet-controller";

import { internalFetch } from "./internal-fetch.js";

export interface GiteaHttpToken {
  readonly username: string;
  readonly token: string;
  readonly authorizationHeader: string;
  readonly remoteBaseUrl: string;
  readonly expiresAt: number;
}

export type BrokeredGitHost = Pick<
  ManagedGitHost,
  "registerKey" | "listKeys" | "releaseKey" | "ensureOwner" | "ensureRepo" | "repoExists" | "archiveRepo"
> & {
  issueHttpToken(slug: string): Promise<GiteaHttpToken>;
  ensureHttpToken?: (slug: string, opts?: { forceRefresh?: boolean; now?: number }) => Promise<GiteaHttpToken>;
  cachedHttpToken?: (slug: string, now?: number) => GiteaHttpToken | null;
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

function parseGiteaHttpToken(value: unknown): GiteaHttpToken {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → malformed response");
  }
  const record = value as Record<string, unknown>;
  if (
    typeof record.username !== "string" || record.username.length === 0 ||
    typeof record.token !== "string" || record.token.length === 0 ||
    typeof record.authorizationHeader !== "string" || record.authorizationHeader.length === 0 ||
    typeof record.remoteBaseUrl !== "string" || record.remoteBaseUrl.length === 0 ||
    typeof record.expiresAt !== "number" || !Number.isFinite(record.expiresAt)
  ) {
    throw new Error("gitea-broker POST /internal/gitea/http-token → missing required token fields");
  }
  return {
    username: record.username,
    token: record.token,
    authorizationHeader: record.authorizationHeader,
    remoteBaseUrl: record.remoteBaseUrl,
    expiresAt: record.expiresAt,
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
  httpTokenCache.set(slug, token);
}

export function clearCachedGiteaHttpToken(slug: string): void {
  httpTokenCache.delete(slug);
  inFlightHttpTokens.delete(slug);
}

export function clearAllCachedGiteaHttpTokens(): void {
  httpTokenCache.clear();
  inFlightHttpTokens.clear();
}

async function resolveGiteaHttpToken(
  slug: string,
  issuer: (slug: string) => Promise<GiteaHttpToken>,
  opts: { forceRefresh?: boolean; now?: number } = {},
): Promise<GiteaHttpToken> {
  const now = opts.now ?? Date.now();
  if (!opts.forceRefresh) {
    const cached = httpTokenCache.get(slug);
    if (cached && now < cached.expiresAt - HTTP_TOKEN_REFRESH_MARGIN_MS) {
      return cached;
    }
  }
  const existing = inFlightHttpTokens.get(slug);
  if (existing) return existing;
  const pending = issuer(slug)
    .then((issued) => {
      httpTokenCache.set(slug, issued);
      return issued;
    })
    .finally(() => {
      inFlightHttpTokens.delete(slug);
    });
  inFlightHttpTokens.set(slug, pending);
  return pending;
}

export async function ensureGiteaHttpToken(
  slug: string,
  opts: { forceRefresh?: boolean; now?: number } = {},
): Promise<GiteaHttpToken> {
  return resolveGiteaHttpToken(slug, (s) => brokeredGitHost.issueHttpToken(s), opts);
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

  cachedHttpToken: getCachedGiteaHttpToken,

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

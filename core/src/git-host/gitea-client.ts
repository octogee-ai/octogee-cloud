import { logger } from "../http/logging.js";
import { containsAsciiControlCharacter } from "@octogee/shared/types/text-validation";

export const GITEA_URL =
  process.env.GITEA_URL ||
  `http://octogee-gitea-http.${process.env.K8S_NAMESPACE || "octogee"}.svc.cluster.local:3000`;

function giteaEndpoint(path: string, query = ""): string {
  const url = new URL(GITEA_URL);
  if ((url.protocol !== "http:" && url.protocol !== "https:") || url.username || url.password || url.search || url.hash) {
    throw new Error("Invalid GITEA_URL configuration");
  }
  url.pathname = `${url.pathname.replace(/\/$/, "")}/api/v1/${path}`;
  url.search = query;
  return url.href;
}

function giteaName(name: string): string {
  if (!/^[A-Za-z0-9_.-]+$/.test(name) || name === "." || name === "..") {
    throw new Error("Invalid Gitea name");
  }
  return encodeURIComponent(name);
}

function encodeGiteaPathSegment(segment: string): string {
  if (segment.includes("\\") || containsAsciiControlCharacter(segment) || segment.split("/").some((part) => part === "." || part === "..")) {
    throw new Error("Invalid Gitea API path");
  }
  return encodeURIComponent(segment);
}

function giteaContentPath(org: string, repo: string, filePath?: string): string {
  const base = `repos/${giteaName(org)}/${giteaName(repo)}/contents`;
  return filePath === undefined ? base : `${base}/${filePath.split("/").map(encodeGiteaPathSegment).join("/")}`;
}

export function getToken(): string {
  const token = process.env.GITEA_TOKEN;
  if (!token) throw new Error("GITEA_TOKEN not configured");
  return token;
}

type GiteaFetchOptions = {
  token: string;
  org: string;
  path: string;
  method: string;
  body: unknown | undefined;
  allow404: boolean;
  sudo?: string;
  signal?: AbortSignal;
};

async function giteaFetch({
  token,
  org,
  path,
  method,
  body,
  allow404,
  sudo,
  signal,
}: GiteaFetchOptions): Promise<unknown | null> {
  // Defense at the impersonation sink: the Sudo header carries a privileged identity,
  // so reject anything that isn't a clean Gitea username (no CRLF/space → no header
  // injection), regardless of how callers derived it.
  if (sudo !== undefined && !/^[A-Za-z0-9][A-Za-z0-9._-]*$/.test(sudo)) {
    throw new Error(`Refusing Gitea Sudo with unsafe identity: ${JSON.stringify(sudo)}`);
  }
  const queryStart = path.indexOf("?");
  const endpoint = queryStart === -1 ? path : path.slice(0, queryStart);
  const query = queryStart === -1 ? "" : path.slice(queryStart);
  const [repo, ...parts] = endpoint.split("/");
  const segments = [giteaName(org), giteaName(repo), ...parts.map((part) => encodeGiteaPathSegment(decodeURIComponent(part)))];
  const url = giteaEndpoint(`repos/${segments.join("/")}`, query);
  const resp = await fetch(url, {
    method,
    signal,
    redirect: "error",
    headers: {
      Authorization: `token ${token}`,
      Accept: "application/json",
      ...(sudo ? { Sudo: sudo } : {}),
      ...(body ? { "Content-Type": "application/json" } : {}),
    },
    ...(body ? { body: JSON.stringify(body) } : {}),
  });
  if (!resp.ok) {
    if (allow404 && resp.status === 404) return null;
    const text = await resp.text().catch(() => "");
    if (resp.status !== 404) {
      logger.error(`Gitea API error: ${resp.status} ${method} ${url}`, {
        response: text.slice(0, 500),
      });
    }
    throw new Error(`Gitea API ${resp.status}`);
  }
  if (resp.status === 204 || resp.status === 304) return null;
  return resp.json();
}

export async function giteaApi(org: string, path: string, method = "GET", body?: unknown, signal?: AbortSignal): Promise<unknown> {
  return giteaFetch({ token: getToken(), org, path, method, body, allow404: false, signal }) as Promise<unknown>;
}

export async function giteaApiAs(token: string, org: string, path: string, method = "GET", body?: unknown): Promise<unknown> {
  return giteaFetch({ token, org, path, method, body, allow404: false }) as Promise<unknown>;
}

async function giteaApiAllowNotFound(org: string, path: string, method = "GET", body?: unknown): Promise<unknown | null> {
  return giteaFetch({ token: getToken(), org, path, method, body, allow404: true });
}

export async function giteaApiAsAllowNotFound(token: string, org: string, path: string, method = "GET", body?: unknown): Promise<unknown | null> {
  return giteaFetch({ token, org, path, method, body, allow404: true });
}

// First-party impersonation: act on Gitea AS the workspace user via the platform
// admin token + Sudo header — Gitea enforces the impersonated user's repo ACL
// (validated live, PLATFORM-CREDENTIAL-BROKERING-SPEC §Tier 1). Replaces the
// per-user PAT: nothing to mint, store, or rotate. `sudoUser` is the gitea
// username, e.g. `ws-${slug}`.
export async function giteaApiAsUser(
  sudoUser: string,
  org: string,
  path: string,
  method = "GET",
  body?: unknown,
): Promise<unknown> {
  return giteaFetch({
    token: getToken(),
    org,
    path,
    method,
    body,
    allow404: false,
    sudo: sudoUser,
  }) as Promise<unknown>;
}

export async function giteaApiAsUserAllowNotFound(
  sudoUser: string,
  org: string,
  path: string,
  method = "GET",
  body?: unknown,
): Promise<unknown | null> {
  return giteaFetch({
    token: getToken(),
    org,
    path,
    method,
    body,
    allow404: true,
    sudo: sudoUser,
  });
}

export async function giteaDeleteRepo(org: string, repo: string): Promise<void> {
  await giteaApiAllowNotFound(org, repo, "DELETE");
}

export async function giteaGetRepo(org: string, repo: string): Promise<unknown | null> {
  return giteaApiAllowNotFound(org, repo);
}

export async function giteaDeleteVerifiedRepo(org: string, repo: string): Promise<void> {
  const existing = await giteaGetRepo(org, repo);
  if (existing === null) return;
  assertExpectedRepo(existing, org, repo);

  await giteaDeleteRepo(org, repo);

  const remaining = await giteaGetRepo(org, repo);
  if (remaining !== null) {
    throw new Error(`Gitea repo ${org}/${repo} still exists after deletion`);
  }
}

function assertExpectedRepo(value: unknown, org: string, repo: string): void {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error(`Gitea returned an invalid repo for ${org}/${repo}`);
  }
  const record = value as Record<string, unknown>;
  const owner = record.owner;
  const ownerName = owner && typeof owner === "object" && !Array.isArray(owner)
    ? (owner as Record<string, unknown>).login ?? (owner as Record<string, unknown>).username
    : undefined;
  if (record.name !== repo || ownerName !== org) {
    throw new Error(`Gitea repo binding mismatch for ${org}/${repo}`);
  }
}

async function giteaAdminFetch(
  method: string,
  path: string,
  body: unknown | undefined,
  allow404: boolean,
  quietErrorStatuses: readonly number[] = [],
): Promise<unknown | null> {
  const url = giteaEndpoint(path);
  const resp = await fetch(url, {
    method,
    redirect: "error",
    headers: {
      Authorization: `token ${getToken()}`,
      Accept: "application/json",
      ...(body ? { "Content-Type": "application/json" } : {}),
    },
    ...(body ? { body: JSON.stringify(body) } : {}),
  });
  if (!resp.ok) {
    if (allow404 && resp.status === 404) return null;
    const text = await resp.text().catch(() => "");
    if (!quietErrorStatuses.includes(resp.status)) {
      logger.error(`Gitea admin error: ${resp.status} ${method} ${url}`, {
        response: text.slice(0, 500),
      });
    }
    const err = new Error(`Gitea API ${resp.status}: ${text.slice(0, 200)}`) as Error & { status: number };
    err.status = resp.status;
    throw err;
  }
  return resp.json();
}

export interface CreatedProjectGiteaRepo {
  created: boolean;
  repositoryId: number;
}

function repositoryIdOf(value: unknown, org: string, repo: string): number {
  assertExpectedRepo(value, org, repo);
  const id = (value as Record<string, unknown>).id;
  if (typeof id !== "number" || !Number.isSafeInteger(id) || id < 1) {
    throw new Error(`Gitea returned an invalid repository ID for ${org}/${repo}`);
  }
  return id;
}

export async function createProjectGiteaRepo(
  org: string,
  repoName: string,
  description: string,
  privateRepo: boolean,
  { defaultBranch = "main", autoInit = true } = {},
): Promise<CreatedProjectGiteaRepo> {
  const repoPath = `repos/${giteaName(org)}/${giteaName(repoName)}`;
  const path = `orgs/${giteaName(org)}/repos`;
  let created: unknown;
  try {
    created = await giteaAdminFetch("POST", path, {
      name: repoName,
      description,
      private: privateRepo,
      auto_init: autoInit,
      default_branch: defaultBranch,
    }, false, [409]);
  } catch (err) {
    if ((err as Error & { status?: number })?.status === 409) {
      const existing = await giteaAdminFetch(
        "GET",
        repoPath,
        undefined,
        true,
      );
      if (existing === null) {
        throw new Error(`Gitea repo conflict without existing repo for ${org}/${repoName}`);
      }
      const repositoryId = repositoryIdOf(existing, org, repoName);
      const record = existing as Record<string, unknown>;
      if (record.private !== privateRepo || record.default_branch !== defaultBranch) {
        throw new Error(`Gitea repo configuration mismatch for ${org}/${repoName}`);
      }
      return { created: false, repositoryId };
    }
    throw err;
  }
  return { created: true, repositoryId: repositoryIdOf(created, org, repoName) };
}

export async function giteaWriteFile(
  org: string,
  repoName: string,
  filePath: string,
  content: string,
  commitMessage: string,
): Promise<void> {
  const path = giteaContentPath(org, repoName, filePath);
  const existing = await giteaAdminFetch("GET", path, undefined, true);
  if (existing !== null) return;
  await giteaAdminFetch("POST", path, {
    message: commitMessage,
    content: Buffer.from(content, "utf-8").toString("base64"),
    branch: "main",
  }, false);
}

export async function giteaWriteFiles(
  org: string,
  repoName: string,
  files: ReadonlyArray<{ path: string; content: string }>,
  commitMessage: string,
): Promise<void> {
  const absent: Array<{ path: string; content: string }> = [];
  for (const file of files) {
    const existing = await giteaAdminFetch("GET", giteaContentPath(org, repoName, file.path), undefined, true);
    if (existing === null) absent.push(file);
    else logger.info("Repository seed preserved an existing file", { org, repoName, path: file.path });
  }
  if (absent.length === 0) return;
  await giteaCreateFiles(giteaContentPath(org, repoName), absent, commitMessage);
}

export async function giteaWriteFilesIfAllAbsent(
  org: string,
  repoName: string,
  files: ReadonlyArray<{ path: string; content: string | Buffer }>,
  commitMessage: string,
): Promise<void> {
  if (files.length === 0) return;
  for (const file of files) {
    const existing = await giteaAdminFetch("GET", giteaContentPath(org, repoName, file.path), undefined, true);
    if (existing !== null) return;
  }
  await giteaCreateFiles(giteaContentPath(org, repoName), files, commitMessage);
}

async function giteaCreateFiles(
  contentsPath: string,
  files: ReadonlyArray<{ path: string; content: string | Buffer }>,
  commitMessage: string,
): Promise<void> {
  await giteaAdminFetch("POST", contentsPath, {
    message: commitMessage,
    branch: "main",
    files: files.map((file) => ({
      operation: "create",
      path: file.path,
      content: (typeof file.content === "string" ? Buffer.from(file.content, "utf-8") : file.content).toString("base64"),
    })),
  }, false);
}

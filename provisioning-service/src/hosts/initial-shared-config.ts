import { randomUUID } from "node:crypto";
import { systemConfigRepoName } from "@octogee/core/gitea-naming";
import { HostError } from "./host-error.js";

interface HostResponse {
  status: number;
  json: unknown;
}

type Request = (method: "GET" | "POST", path: string, body?: unknown) => Promise<HostResponse>;
const COMMIT = /^[a-f0-9]{40}$/u;
const EMPTY_PREFERENCES = Buffer.from("{}\n").toString("base64");

function object(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

function mainRefCommit(value: unknown): string | null {
  if (!Array.isArray(value) || value.length !== 1 || object(value[0]).ref !== "refs/heads/main") return null;
  const id = object(object(value[0]).object).sha;
  return typeof id === "string" && COMMIT.test(id) ? id : null;
}

function repositoryIdentity(value: unknown, owner: string, startedAt: number, gitCreatedAt: number): number | null {
  const repo = object(value);
  const born = typeof repo.created_at === "string" ? Date.parse(repo.created_at) : NaN;
  if (!Number.isSafeInteger(repo.id) || repo.full_name !== `${owner}/${systemConfigRepoName()}` ||
      repo.private !== true || repo.archived !== false || repo.mirror !== false || repo.default_branch !== "main" ||
      born < Math.floor(startedAt / 1000) * 1000 || born > gitCreatedAt || !Number.isFinite(born)) return null;
  return Number(repo.id);
}

function hasNoBranchesOrTags(branches: HostResponse, tags: HostResponse): boolean {
  return branches.status === 200 && (branches.json === null || Array.isArray(branches.json) && branches.json.length === 0) &&
    tags.status === 200 && Array.isArray(tags.json) && tags.json.length === 0;
}

function createdRootCommit(response: HostResponse): string {
  const root = object(object(response.json).commit);
  const commit = root.sha;
  if (response.status !== 201 || typeof commit !== "string" || !COMMIT.test(commit) ||
      !Array.isArray(root.parents) || root.parents.length !== 0) {
    throw new HostError("terminal", "Initial Shared config could not create an unborn branch");
  }
  return commit;
}

export async function initializeSharedSystemConfig(
  input: { owner: string; startedAt: number; gitCreatedAt: number },
  request: Request,
): Promise<string> {
  const { owner, startedAt, gitCreatedAt } = input;
  const path = `/repos/${encodeURIComponent(owner)}/${systemConfigRepoName()}`;
  const getRepo = () => request("GET", path);
  const getMain = () => request("GET", `${path}/git/refs/heads/main`);
  const repo = await getRepo();
  const id = repositoryIdentity(repo.json, owner, startedAt, gitCreatedAt);
  if (![repo.status === 200, id !== null].every(Boolean)) throw new HostError("terminal", "Initial Shared config repository identity is unavailable");
  const main = await getMain();
  const existing = main.status === 200 ? mainRefCommit(main.json) : null;
  if (existing) return existing;
  if (main.status !== 404 || object(repo.json).empty !== true) {
    throw new HostError("terminal", "Initial Shared config repository is not proven unborn");
  }
  const [branches, tags] = await Promise.all([
    request("GET", `${path}/branches?limit=1`), request("GET", `${path}/tags?limit=1`),
  ]);
  if (!hasNoBranchesOrTags(branches, tags)) {
    throw new HostError("terminal", "Initial Shared config repository has existing refs or could not be verified");
  }
  const current = await getRepo();
  if (![current.status === 200, repositoryIdentity(current.json, owner, startedAt, gitCreatedAt) === id, object(current.json).empty === true].every(Boolean)) {
    throw new HostError("terminal", "Initial Shared config repository changed before creation");
  }
  const created = await request("POST", `${path}/contents`, {
    branch: `octogee-unborn-${randomUUID()}`,
    new_branch: "main",
    force_push: false,
    message: "Initialize Shared owner preferences",
    files: [{ operation: "create", path: "openclaw.json", content: EMPTY_PREFERENCES }],
  });
  const commit = createdRootCommit(created);
  const [readback, finalRepo, file] = await Promise.all([
    getMain(), getRepo(), request("GET", `${path}/contents/openclaw.json?ref=${commit}`),
  ]);
  if (![readback.status === 200, mainRefCommit(readback.json) === commit, finalRepo.status === 200,
    repositoryIdentity(finalRepo.json, owner, startedAt, gitCreatedAt) === id,
    file.status === 200, object(file.json).encoding === "base64", object(file.json).content === EMPTY_PREFERENCES].every(Boolean)) {
    throw new HostError("terminal", "Initial Shared config canonical readback failed");
  }
  return commit;
}

import { randomUUID } from "node:crypto";
import { systemConfigRepoName } from "@octogee/core/gitea-naming";
import { HostError } from "./host-error.js";

interface HostResponse {
  status: number;
  json: unknown;
}

type Request = (method: "GET" | "POST", path: string, body?: unknown) => Promise<HostResponse>;
const COMMIT = /^[a-f0-9]{40}$/u;
const INITIAL_CONFIG_FILES = [
  { path: "openclaw.json", content: "{}\n" },
  { path: ".octogee.json", content: JSON.stringify({ schemaVersion: 5, lastMigration: "initial" }, null, 2) + "\n" },
  { path: ".gitignore", content: "*.bak\n*.tmp\n" },
].map(({ path, content }) => ({ operation: "create", path, content: Buffer.from(content).toString("base64") }));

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
): Promise<string | null> {
  const { owner, startedAt, gitCreatedAt } = input;
  const path = `/repos/${encodeURIComponent(owner)}/${systemConfigRepoName()}`;
  const getRepo = () => request("GET", path);
  const getMain = () => request("GET", `${path}/git/refs/heads/main`);
  const repo = await getRepo();
  const id = repositoryIdentity(repo.json, owner, startedAt, gitCreatedAt);
  if (![repo.status === 200, id !== null].every(Boolean)) throw new HostError("terminal", "Initial Shared config repository identity is unavailable");
  const main = await getMain();
  const existing = main.status === 200 ? mainRefCommit(main.json) : null;
  if (existing) return null;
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
    files: INITIAL_CONFIG_FILES,
  });
  const commit = createdRootCommit(created);
  const files = INITIAL_CONFIG_FILES.map(async ({ path: filename, content }) => {
    const file = await request("GET", `${path}/contents/${filename}?ref=${commit}`);
    return file.status === 200 && object(file.json).encoding === "base64" && object(file.json).content === content;
  });
  const [readback, finalRepo, verifiedFiles] = await Promise.all([getMain(), getRepo(), Promise.all(files)]);
  if (![readback.status === 200, mainRefCommit(readback.json) === commit, finalRepo.status === 200,
    repositoryIdentity(finalRepo.json, owner, startedAt, gitCreatedAt) === id, ...verifiedFiles].every(Boolean)) {
    throw new HostError("terminal", "Initial Shared config canonical readback failed");
  }
  return commit;
}

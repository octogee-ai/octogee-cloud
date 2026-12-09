import { CUSTOMERS_DIR } from "@octogee/core/config";
import type { CleanWorkspaceAnchor } from "@octogee/core/fleet-migration-client";
import { execFile } from "node:child_process";
import type { Dirent } from "node:fs";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { promisify } from "node:util";
import type { MigrationHandlerDeps } from "./shared.js";

const execFileAsync = promisify(execFile);
export const SYSTEM_CONFIG_COMMIT = /^[0-9a-f]{40,64}$/;
const WORKSPACE_ALLOWED_IGNORED = new Set([".system/", "projects/"]);
const PROJECT_ALLOWED_IGNORED = new Set<string>();

async function runGitCommand(cwd: string, args: string[], trim = true): Promise<string | null> {
  try {
    const { stdout } = await execFileAsync("git", ["-C", cwd, ...args], {
      timeout: 5_000,
      maxBuffer: 1024 * 1024,
    });
    return trim ? stdout.trim() : stdout;
  } catch {
    return null;
  }
}

export function validProjectCommits(value: unknown): Record<string, string> | undefined {
  if (value === undefined) return {};
  if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
  const out: Record<string, string> = {};
  for (const [name, commit] of Object.entries(value as Record<string, unknown>)) {
    if (!name || name === "." || name === ".." || name.includes("/") || name.includes("\\")) return undefined;
    if (typeof commit !== "string" || !SYSTEM_CONFIG_COMMIT.test(commit)) return undefined;
    out[name] = commit;
  }
  return out;
}

export function sameProjectCommits(left: Record<string, string>, right: Record<string, string>): boolean {
  const leftKeys = Object.keys(left);
  const rightKeys = Object.keys(right);
  if (leftKeys.length !== rightKeys.length) return false;
  return leftKeys.every((key) => left[key] === right[key]);
}

async function hasUnsyncedBlobs(dir: string): Promise<boolean> {
  let entries: Dirent[];
  try {
    const stat = await fs.lstat(dir);
    if (stat.isSymbolicLink() || !stat.isDirectory()) return true;
    entries = await fs.readdir(dir, { withFileTypes: true });
  } catch (error) {
    return (error as NodeJS.ErrnoException).code !== "ENOENT";
  }
  for (const entry of entries) {
    if (entry.isSymbolicLink()) return true;
    if (entry.isDirectory()) {
      if (await hasUnsyncedBlobs(path.join(dir, entry.name))) return true;
      continue;
    }
    if (!entry.name.startsWith(".")) return true;
  }
  return false;
}

async function isRealDirectory(dir: string): Promise<boolean> {
  try {
    const stat = await fs.lstat(dir);
    return stat.isDirectory() && !stat.isSymbolicLink();
  } catch {
    return false;
  }
}

async function readRealProjectEntries(projectsDir: string): Promise<string[] | "missing" | null> {
  try {
    const stat = await fs.lstat(projectsDir);
    if (stat.isSymbolicLink() || !stat.isDirectory()) return null;
    const entries = await fs.readdir(projectsDir, { withFileTypes: true });
    const names: string[] = [];
    for (const entry of entries) {
      if (entry.isSymbolicLink() || !entry.isDirectory()) return null;
      names.push(entry.name);
    }
    return names;
  } catch (error) {
    return (error as NodeJS.ErrnoException).code === "ENOENT" ? "missing" : null;
  }
}

async function verifyTargetProjectsAtAnchor(
  projectsDir: string,
  expectedProjectCommits: Record<string, string>,
): Promise<boolean> {
  const actualNames = await readRealProjectEntries(projectsDir);
  const expectedNames = Object.keys(expectedProjectCommits);
  if (actualNames === "missing") return expectedNames.length === 0;
  if (actualNames === null || actualNames.length !== expectedNames.length) return false;
  for (const projectName of expectedNames) {
    if (!actualNames.includes(projectName)) return false;
    const projectDir = path.join(projectsDir, projectName);
    const projectHead = await runGitCommand(projectDir, ["rev-parse", "--verify", "HEAD"]);
    if (projectHead !== expectedProjectCommits[projectName]) return false;
    if (!await gitWorktreeCleanForAnchor(projectDir, PROJECT_ALLOWED_IGNORED, false)) return false;
  }
  return true;
}

async function gitWorktreeCleanForAnchor(
  repoDir: string,
  allowedIgnored: ReadonlySet<string>,
  allowEmptyBlobsDir: boolean,
): Promise<boolean> {
  const status = await runGitCommand(
    repoDir,
    ["status", "--porcelain=v1", "-z", "--untracked-files=all", "--ignored=matching"],
    false,
  );
  if (status === null) return false;
  for (const record of status.split("\0")) {
    if (!record) continue;
    if (!record.startsWith("!! ")) return false;
    const ignoredPath = record.slice(3);
    if (allowedIgnored.has(ignoredPath)) continue;
    if (allowEmptyBlobsDir && ignoredPath === ".blobs/") {
      if (await hasUnsyncedBlobs(path.join(repoDir, ".blobs"))) return false;
      continue;
    }
    return false;
  }
  return true;
}

async function inspectCleanGitRepo(
  repoDir: string,
  allowedIgnored: ReadonlySet<string>,
  allowEmptyBlobsDir: boolean,
): Promise<{ commit: string; remoteCommit: string } | null> {
  let stat: Awaited<ReturnType<typeof fs.lstat>>;
  try {
    stat = await fs.lstat(repoDir);
  } catch {
    return null;
  }
  if (!stat.isDirectory() || stat.isSymbolicLink()) return null;
  const commit = await runGitCommand(repoDir, ["rev-parse", "--verify", "HEAD"]);
  if (!commit || !SYSTEM_CONFIG_COMMIT.test(commit)) return null;
  const branch = await runGitCommand(repoDir, ["symbolic-ref", "--short", "-q", "HEAD"]);
  if (!branch) return null;
  if (!await gitWorktreeCleanForAnchor(repoDir, allowedIgnored, allowEmptyBlobsDir)) return null;
  const ahead = await runGitCommand(repoDir, ["rev-list", "--count", "@{u}..HEAD"]);
  if (ahead !== "0") return null;
  const remoteOutput = await runGitCommand(repoDir, ["ls-remote", "--heads", "origin", `refs/heads/${branch}`]);
  const remoteCommit = remoteOutput?.split(/\s+/)[0] ?? "";
  if (!SYSTEM_CONFIG_COMMIT.test(remoteCommit) || remoteCommit !== commit) return null;
  return { commit, remoteCommit };
}

export async function inspectCleanWorkspaceAnchor(workspaceDir: string): Promise<CleanWorkspaceAnchor | null> {
  const workspace = await inspectCleanGitRepo(workspaceDir, WORKSPACE_ALLOWED_IGNORED, true);
  if (!workspace) return null;
  const projectsDir = path.join(workspaceDir, "projects");
  const projectCommits: Record<string, string> = {};
  let entries: Dirent[];
  try {
    const stat = await fs.lstat(projectsDir);
    if (stat.isSymbolicLink() || !stat.isDirectory()) return null;
    entries = await fs.readdir(projectsDir, { withFileTypes: true });
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") {
      return { commit: workspace.commit, remoteCommit: workspace.remoteCommit, clean: true, projectCommits };
    }
    return null;
  }
  for (const entry of entries) {
    if (entry.isSymbolicLink() || !entry.isDirectory()) return null;
    const projectRepo = await inspectCleanGitRepo(path.join(projectsDir, entry.name), PROJECT_ALLOWED_IGNORED, false);
    if (!projectRepo) return null;
    projectCommits[entry.name] = projectRepo.commit;
  }
  return { commit: workspace.commit, remoteCommit: workspace.remoteCommit, clean: true, projectCommits };
}

export async function resolveCleanWorkspaceAnchor(deps: MigrationHandlerDeps, slug: string): Promise<CleanWorkspaceAnchor | null> {
  return deps.inspectCleanWorkspaceAnchor
    ? deps.inspectCleanWorkspaceAnchor(slug)
    : inspectCleanWorkspaceAnchor(path.join(CUSTOMERS_DIR, slug));
}

export async function verifyTargetWorkspaceAtAnchor(
  slug: string,
  importDir: string,
  commit: string,
  expectedProjectCommits: Record<string, string>,
): Promise<boolean> {
  if (!SYSTEM_CONFIG_COMMIT.test(commit)) return false;
  const workspaceDir = path.join(importDir, "customers", slug);
  if (!await isRealDirectory(workspaceDir)) return false;
  const head = await runGitCommand(workspaceDir, ["rev-parse", "--verify", "HEAD"]);
  if (head !== commit) return false;
  if (!await gitWorktreeCleanForAnchor(workspaceDir, WORKSPACE_ALLOWED_IGNORED, true)) return false;
  return verifyTargetProjectsAtAnchor(path.join(workspaceDir, "projects"), expectedProjectCommits);
}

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

async function inspectCleanGitRepo(repoDir: string): Promise<CleanWorkspaceAnchor | null> {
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
  const status = await runGitCommand(repoDir, ["status", "--porcelain=v1", "--untracked-files=all"], false);
  if (status === null || status.replace(/\r?\n/g, "").length > 0) return null;
  const ahead = await runGitCommand(repoDir, ["rev-list", "--count", "@{u}..HEAD"]);
  if (ahead !== "0") return null;
  const remoteOutput = await runGitCommand(repoDir, ["ls-remote", "--heads", "origin", `refs/heads/${branch}`]);
  const remoteCommit = remoteOutput?.split(/\s+/)[0] ?? "";
  if (!SYSTEM_CONFIG_COMMIT.test(remoteCommit) || remoteCommit !== commit) return null;
  return { commit, remoteCommit, clean: true };
}

export async function inspectCleanWorkspaceAnchor(workspaceDir: string): Promise<CleanWorkspaceAnchor | null> {
  const workspace = await inspectCleanGitRepo(workspaceDir);
  if (!workspace) return null;
  const projectsDir = path.join(workspaceDir, "projects");
  let entries: Dirent[];
  try {
    const stat = await fs.lstat(projectsDir);
    if (stat.isSymbolicLink() || !stat.isDirectory()) return null;
    entries = await fs.readdir(projectsDir, { withFileTypes: true });
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return workspace;
    return null;
  }
  for (const entry of entries) {
    if (entry.isSymbolicLink() || !entry.isDirectory()) return null;
    if (!await inspectCleanGitRepo(path.join(projectsDir, entry.name))) return null;
  }
  return workspace;
}

export async function resolveCleanWorkspaceAnchor(deps: MigrationHandlerDeps, slug: string): Promise<CleanWorkspaceAnchor | null> {
  return deps.inspectCleanWorkspaceAnchor
    ? deps.inspectCleanWorkspaceAnchor(slug)
    : inspectCleanWorkspaceAnchor(path.join(CUSTOMERS_DIR, slug));
}

export async function verifyTargetWorkspaceAtAnchor(slug: string, importDir: string, commit: string): Promise<boolean> {
  if (!SYSTEM_CONFIG_COMMIT.test(commit)) return false;
  const workspaceDir = path.join(importDir, "customers", slug);
  try {
    const stat = await fs.lstat(workspaceDir);
    if (!stat.isDirectory() || stat.isSymbolicLink()) return false;
  } catch {
    return false;
  }
  const head = await runGitCommand(workspaceDir, ["rev-parse", "--verify", "HEAD"]);
  if (head !== commit) return false;
  const status = await runGitCommand(workspaceDir, ["status", "--porcelain=v1", "--untracked-files=all"], false);
  return status !== null && status.replace(/\r?\n/g, "").length === 0;
}

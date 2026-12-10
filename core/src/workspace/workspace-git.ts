import { spawn } from "node:child_process";
import { lstatSync, promises as fs } from "node:fs";
import * as path from "node:path";

import { acquireWorkspaceMutationLeaseSync, projectMutationLeaseGitDir } from "../workspace-mutation-lease.js";
import { GITHUB_PROJECT_METADATA_PATHS, PROJECT_AGENT_WORKSPACE_PARTS, githubCheckpointBranch, type CheckoutRepository } from "@octogee/shared/types/project";
import { findUnsafeGitMetadataEntry, readGitMetadataText } from "../git-metadata.js";
import { internalFetch } from "../internal-fetch.js";
import { isDuplicateAssetUpload } from "./workspace-manifest-conflict.js";
import { MANIFEST_OBJECT_SUFFIX } from "../workspace-manifest.js";

const MAX_OUTPUT_BYTES = 4 * 1024 * 1024;
const GIT_TIMEOUT_MS = 5_000;

const GIT_PUSH_TIMEOUT_MS = 60_000;
const GIT_COMMIT_TIMEOUT_MS = 30_000;

const END_OF_OPTIONS = "--end-of-options";

const RECORD_SEPARATOR = String.fromCharCode(0x1e);
const UNIT_SEPARATOR = String.fromCharCode(0x1f);
const NUL = String.fromCharCode(0x00);

export type WorkspaceGitError =
  | { code: "NOT_A_REPO"; cwd: string }
  | { code: "CUSTOMER_DIR_MISSING"; cwd: string }
  | { code: "TIMEOUT"; cwd: string; durationMs: number }
  | { code: "GIT_FAILED"; cwd: string; status: number; stderr: string }
  | { code: "OUTPUT_TOO_LARGE"; cwd: string; cap: number }
  | { code: "WORKSPACE_BUSY"; cwd: string }
  | { code: "BLOB_DIVERSION_FAILED"; cwd: string; paths: string[] }
  | { code: "REPOSITORY_MISMATCH"; cwd: string; expected: number | null; recorded: number | null }
  | { code: "INTERNAL"; message: string };

export const OPENCLAW_WORKSPACE_SCRATCH_PATH = ".openclaw/tmp";

export interface WorkspaceGitStatusEntry {
  path: string;
  change: "modified" | "added" | "deleted" | "untracked" | "renamed";
}

export interface WorkspaceGitLogEntry {
  sha: string;
  author: string;
  ts: number;
  subject: string;
}

const SAFE_SLUG_RE = /^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$/;

export function isSafeSlug(slug: string): boolean {
  return SAFE_SLUG_RE.test(slug);
}

export async function resolveUserDir(
  usersRoot: string,
  slug: string,
): Promise<string | null> {
  if (!isSafeSlug(slug)) return null;
  return verifyGitDir(usersRoot, [slug]);
}

export async function resolveProjectDir(
  usersRoot: string,
  slug: string,
  projectSlug: string,
): Promise<string | null> {
  if (!isSafeSlug(slug) || !isSafeSlug(projectSlug)) return null;
  return verifyGitDir(usersRoot, [slug, "projects", projectSlug]);
}

async function verifyGitDir(usersRoot: string, parts: readonly string[]): Promise<string | null> {
  try {
    const root = path.resolve(usersRoot);
    const prefix = root.endsWith(path.sep) ? root : `${root}${path.sep}`;
    let dir = root;
    if (!(await fs.lstat(root)).isDirectory()) return null;
    for (const part of parts) {
      dir = path.resolve(dir, part);
      if (!dir.startsWith(prefix)) return null;
      if (!(await fs.lstat(dir)).isDirectory()) return null;
    }
    const metadataPath = path.resolve(dir, ".git");
    if (!metadataPath.startsWith(prefix)) return null;
    const metadata = await fs.lstat(metadataPath);
    return metadata.isDirectory() || metadata.isFile() ? dir : null;
  } catch {
    return null;
  }
}

export async function gitStatus(
  customerDir: string,
  options: { untracked?: "normal" | "all" } = {},
): Promise<{ ok: true; entries: WorkspaceGitStatusEntry[] } | { ok: false; error: WorkspaceGitError }> {
  const args = ["status", "--porcelain=v1", "-z"];
  if (options.untracked === "all") args.push("-uall");
  const r = await runGit(customerDir, args);
  if (!r.ok) return r;
  return { ok: true, entries: parsePorcelain(r.stdout) };
}

export async function gitDiff(
  customerDir: string,
  options: { path?: string; ref?: string } = {},
): Promise<{ ok: true; diff: string } | { ok: false; error: WorkspaceGitError }> {

const args = ["diff", "--no-color", "--no-ext-diff", END_OF_OPTIONS, options.ref ?? "HEAD"];
  if (options.path) {
    args.push("--", options.path);
  }
  const r = await runGit(customerDir, args);
  if (!r.ok) return r;
  return { ok: true, diff: r.stdout };
}

export async function gitCommitDiff(
  customerDir: string,
  sha: string,
): Promise<{ ok: true; diff: string } | { ok: false; error: WorkspaceGitError }> {
  const args = [
    "diff-tree",
    "--no-commit-id",
    "--no-color",
    "--no-ext-diff",
    "-p",
    "-r",
    "--root",
    END_OF_OPTIONS,
    sha,
  ];
  const r = await runGit(customerDir, args);
  if (!r.ok) return r;
  return { ok: true, diff: r.stdout };
}

export async function gitLog(
  customerDir: string,
  options: { limit?: number; branch?: string } = {},
): Promise<{ ok: true; entries: WorkspaceGitLogEntry[] } | { ok: false; error: WorkspaceGitError }> {
  const limit = clampLimit(options.limit ?? 20);
  
  const FMT = `%H${UNIT_SEPARATOR}%aN${UNIT_SEPARATOR}%ct${UNIT_SEPARATOR}%s${RECORD_SEPARATOR}`;
  const args = ["log", "--no-ext-diff", `-n${limit}`, `--pretty=format:${FMT}`, END_OF_OPTIONS];
  if (options.branch) args.push(options.branch);
  const r = await runGit(customerDir, args);
  if (!r.ok) return r;
  return { ok: true, entries: parseLog(r.stdout) };
}

export interface CommitAuthor {
  name: string;
  email: string;
}

export interface CommitResult {
  sha: string;
  
  empty: boolean;
}

async function stageWorkspaceChanges(customerDir: string, excluded: string[], reserved: readonly string[]): Promise<GitRunOk | GitFailure> {
  if (!excluded.length && !reserved.length) return runGit(customerDir, ["add", "-A"]);
  const changes = await runGit(customerDir, ["ls-files", "--modified", "--deleted", "--others", "--exclude-standard", "-z", "--", ".", ...[...excluded, ...reserved].map(file => `:(exclude,literal)${file}`)]);
  if (!changes.ok) return changes;
  const paths = [...new Set(changes.stdout.split(NUL).filter(Boolean))];
  if (paths.length) {
    const added = await runGit(customerDir, ["add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul"], {
      input: paths.map(file => `:(literal)${file}${NUL}`).join(""),
    });
    if (!added.ok) return added;
  }
  if (reserved.length) {
    const reset = await runGit(customerDir, ["reset", "-q", "HEAD", "--", ...reserved]);
    if (!reset.ok) return reset;
  }
  if (excluded.length) {
    return runGit(customerDir, ["rm", "-r", "--cached", "--ignore-unmatch", "--", ...excluded.map(file => `:(literal)${file}`)]);
  }
  return changes;
}

async function stageWorkspaceCommit(
  customerDir: string,
  excludePaths: string[],
): Promise<{ ok: true; empty: boolean } | GitFailure> {
  const checkpoint = checkpointBranch(customerDir);
  if (checkpoint) {
    const checked = await assertCheckpointBranch(customerDir, checkpoint);
    if (!checked.ok) return checked;
  }
  const identity = userGitIdentity(customerDir);
  const workspace = identity && path.resolve(customerDir) === path.join(identity.usersRoot, identity.slug);
  const excluded = [...new Set([...excludePaths, OPENCLAW_WORKSPACE_SCRATCH_PATH, ...(workspace ? [PROJECT_AGENT_WORKSPACE_PARTS.join("/")] : [])])];
  const reserved = checkpoint || isTrustedGithubUserCheckout(customerDir) ? GITHUB_PROJECT_METADATA_PATHS : [];
  const staged = await stageWorkspaceChanges(customerDir, excluded, reserved);
  if (!staged.ok) return staged;

  const statusRes = await runGit(customerDir, excluded.length || reserved.length ? ["diff", "--cached", "--name-only", "-z"] : ["status", "--porcelain=v1", "-z"]);
  if (!statusRes.ok) return statusRes;
  return { ok: true, empty: !statusRes.stdout };
}

export async function gitCommit(
  customerDir: string,
  options: { message: string; author: CommitAuthor; excludePaths?: string[]; repository: CheckoutRepository },
): Promise<{ ok: true; result: CommitResult } | { ok: false; error: WorkspaceGitError }> {
  const bound = requireCheckoutRepository(customerDir, options.repository);
  if (!bound.ok) return bound;
  const message = options.message.trim();
  if (!message || message.length > 5_000) {
    return { ok: false, error: { code: "INTERNAL", message: "commit message empty or too long" } };
  }

  const staged = await stageWorkspaceCommit(customerDir, options.excludePaths ?? []);
  if (!staged.ok) return staged;
  if (staged.empty) return { ok: true, result: { sha: "", empty: true } };

  const commitRes = await runGit(
    customerDir,
    [
      "-c", `user.name=${options.author.name}`,
      "-c", `user.email=${options.author.email}`,
      "commit",
      "--no-verify",
      "-m", message,
    ],
    { timeoutMs: GIT_COMMIT_TIMEOUT_MS },
  );
  if (!commitRes.ok) return commitRes;

  const shaRes = await runGit(customerDir, ["rev-parse", "HEAD"]);
  if (!shaRes.ok) return shaRes;
  return { ok: true, result: { sha: shaRes.stdout.trim(), empty: false } };
}

export interface CommitAndPushResult {
  committed: boolean;
  pushed: boolean;
  nothingToCommit: boolean;
  commit?: string;
  pushError?: string;
}

const FULL_COMMIT_HASH = /^[0-9a-f]{40}$/u;

export async function gitHeadCommit(
  customerDir: string,
): Promise<{ ok: true; commit: string } | { ok: false; error: WorkspaceGitError }> {
  const head = await runGit(customerDir, ["rev-parse", "--verify", "HEAD^{commit}"]);
  if (!head.ok) return head;
  const commit = head.stdout.trim();
  if (!FULL_COMMIT_HASH.test(commit)) {
    return { ok: false, error: { code: "INTERNAL", message: "HEAD is not a full 40-character commit hash" } };
  }
  return { ok: true, commit };
}

export type WorkspaceCommitPreparation =
  | { ok: true; excludePaths?: string[] }
  | { ok: false; error: WorkspaceGitError };

export interface CommitAndPushOptions {
  message: string;
  author: CommitAuthor;
  beforeCommit?: () => Promise<WorkspaceCommitPreparation>;
  assertCurrent?: () => Promise<void>;
  repository: CheckoutRepository;
  skipRemoteSyncWhenClean?: boolean;
}

export type CleanSyncedCheckResult =
  | { ok: true; synced: true; commit: string }
  | { ok: true; synced: false }
  | { ok: false; error: WorkspaceGitError };

export interface CommitAndPushDeps {
  gitCommit: typeof gitCommit;
  gitPreparePush: typeof gitPreparePush;
  gitPush: typeof gitPush;
  gitHeadCommit: typeof gitHeadCommit;
  acquireMutationLease: typeof acquireWorkspaceMutationLeaseSync;
  checkCleanSynced?: typeof checkCleanAndSyncedWithOrigin;
}

const COMMIT_AND_PUSH_DEPS: CommitAndPushDeps = {
  gitCommit,
  gitPreparePush,
  gitPush,
  gitHeadCommit,
  acquireMutationLease: acquireWorkspaceMutationLeaseSync,
  checkCleanSynced: checkCleanAndSyncedWithOrigin,
};

export type WorkspaceRemoteSyncState =
  | "fast-forwarded"
  | "up-to-date"
  | "dirty"
  | "no-upstream";

export async function syncCleanWorkspaceToRemote(
  customerDir: string,
  options: { repository: CheckoutRepository },
): Promise<
  | { ok: true; result: { state: WorkspaceRemoteSyncState } }
  | { ok: false; error: WorkspaceGitError }
> {
  const lease = acquireWorkspaceMutationLeaseSync({
    workspaceDir: customerDir,
    gitDir: workspaceMutationLeaseGitDir(customerDir),
  });
  if (!lease) return { ok: false, error: { code: "WORKSPACE_BUSY", cwd: customerDir } };
  try {
    const bound = requireCheckoutRepository(customerDir, options.repository);
    if (!bound.ok) return bound;
    const statusResult = await gitStatus(customerDir);
    if (!statusResult.ok) return statusResult;
    if (statusResult.entries.length > 0) {
      return { ok: true, result: { state: "dirty" } };
    }

    const branchResult = await runGit(customerDir, ["branch", "--show-current"]);
    if (!branchResult.ok) return branchResult;
    const branch = branchResult.stdout.trim();
    if (!branch) {
      return {
        ok: false,
        error: { code: "INTERNAL", message: "cannot sync a detached workspace HEAD" },
      };
    }

    const upstreamResult = await readOriginUpstream(customerDir, branch);
    if (!upstreamResult.ok) return upstreamResult;
    if (!upstreamResult.branch) {
      return { ok: true, result: { state: "no-upstream" } };
    }

    const headBefore = await runGit(customerDir, ["rev-parse", "HEAD"]);
    if (!headBefore.ok) return headBefore;
    const fetchResult = await runGit(
      customerDir,
      [
        "fetch",
        "--no-tags",
        END_OF_OPTIONS,
        "origin",
        `+refs/heads/${upstreamResult.branch}:refs/remotes/origin/${upstreamResult.branch}`,
      ],
      { timeoutMs: GIT_PUSH_TIMEOUT_MS },
    );
    if (!fetchResult.ok) return fetchResult;
    const mergeResult = await runGit(
      customerDir,
      ["merge", "--ff-only", END_OF_OPTIONS, `origin/${upstreamResult.branch}`],
      { timeoutMs: GIT_COMMIT_TIMEOUT_MS },
    );
    if (!mergeResult.ok) return mergeResult;
    const headAfter = await runGit(customerDir, ["rev-parse", "HEAD"]);
    if (!headAfter.ok) return headAfter;
    return {
      ok: true,
      result: {
        state: headAfter.stdout.trim() === headBefore.stdout.trim()
          ? "up-to-date"
          : "fast-forwarded",
      },
    };
  } finally {
    lease.release();
  }
}

/**
 * Commit local workspace changes and push them — the explicit "save now" an
 * exec-off agent triggers via `workspace_commit`. `gitCommit` reports `empty`
 * when there was nothing to stage (a clean no-op). A push that fails AFTER a
 * successful commit is not fatal: the commit is durable on the PVC and the
 * autosave / pre-stop flush retries the push — we surface `pushed:false` +
 * `pushError` so the caller can tell the user rather than silently swallow it.
 */
export async function commitAndPushWorkspace(
  customerDir: string,
  options: CommitAndPushOptions,
  deps: CommitAndPushDeps = COMMIT_AND_PUSH_DEPS,
): Promise<{ ok: true; result: CommitAndPushResult } | { ok: false; error: WorkspaceGitError }> {
  const lease = deps.acquireMutationLease({
    workspaceDir: customerDir,
    gitDir: workspaceMutationLeaseGitDir(customerDir),
  });
  if (!lease) return { ok: false, error: { code: "WORKSPACE_BUSY", cwd: customerDir } };
  try {
    const fastPath = await tryCleanSyncedFastPath(customerDir, options, deps);
    if (fastPath) return fastPath;
    const prepared = await prepareWorkspaceCommit(customerDir, options);
    if (!prepared.ok) return prepared;
    const commitOptions = prepared.commitOptions;
    await options.assertCurrent?.();
    const checkpoint = checkpointBranch(customerDir);
    const commitRes = await deps.gitCommit(customerDir, commitOptions);
    if (!commitRes.ok) return commitRes;
    const committed = !commitRes.result.empty;
    if (isTrustedGithubUserCheckout(customerDir)) {
      return {
        ok: true,
        result: { committed, pushed: false, nothingToCommit: !committed, pushError: GITHUB_PUBLISH_REQUIRED },
      };
    }
    const prepareRes = checkpoint
      ? await prepareCheckpointPush(customerDir, checkpoint)
      : await deps.gitPreparePush(customerDir, { author: options.author, repository: options.repository });
    if (!prepareRes.ok) {
      return {
        ok: true,
        result: {
          committed,
          pushed: false,
          nothingToCommit: !committed,
          pushError: describeGitError(prepareRes.error),
        },
      };
    }
    await options.assertCurrent?.();
    const head = await deps.gitHeadCommit(customerDir);
    if (!head.ok) return head;
    const pushRes = await deps.gitPush(customerDir, { ...prepareRes.target, commit: head.commit, repository: options.repository });
    if (!pushRes.ok) {
      return {
        ok: true,
        result: {
          committed,
          pushed: false,
          nothingToCommit: !committed,
          pushError: describeGitError(pushRes.error),
        },
      };
    }
    return {
      ok: true,
      result: { committed, pushed: true, nothingToCommit: !committed, commit: head.commit },
    };
  } finally {
    lease.release();
  }
}

async function tryCleanSyncedFastPath(
  customerDir: string,
  options: CommitAndPushOptions,
  deps: CommitAndPushDeps,
): Promise<{ ok: true; result: CommitAndPushResult } | { ok: false; error: WorkspaceGitError } | null> {
  if (!options.skipRemoteSyncWhenClean) return null;
  const checkCleanSynced = deps.checkCleanSynced ?? checkCleanAndSyncedWithOrigin;
  const clean = await checkCleanSynced(customerDir, { repository: options.repository });
  if (!clean.ok) return clean;
  if (!clean.synced) return null;
  return {
    ok: true,
    result: { committed: false, pushed: true, nothingToCommit: true, commit: clean.commit },
  };
}

function expectedRemoteBranchForCleanSync(
  customerDir: string,
  parsed: { head: string; upstream: string },
): string | null {
  const checkpoint = checkpointBranch(customerDir);
  if (checkpoint) {
    return parsed.head === checkpoint && parsed.upstream === `origin/${checkpoint}` ? checkpoint : null;
  }
  return parsed.upstream.startsWith("origin/") ? parsed.upstream.slice("origin/".length) : null;
}

export async function checkCleanAndSyncedWithOrigin(
  customerDir: string,
  options: { repository: CheckoutRepository },
): Promise<CleanSyncedCheckResult> {
  const bound = requireCheckoutRepository(customerDir, options.repository);
  if (!bound.ok) return bound;
  if (isTrustedGithubUserCheckout(customerDir)) return { ok: true, synced: false };
  const status = await runGit(customerDir, ["status", "--porcelain=v2", "--branch", "-z", "--untracked-files=all"]);
  if (!status.ok) return status;
  const parsed = parsePorcelainV2CleanBranch(status.stdout);
  if (!parsed) return { ok: true, synced: false };
  const remoteBranch = expectedRemoteBranchForCleanSync(customerDir, parsed);
  if (!remoteBranch) return { ok: true, synced: false };
  const remote = await readRemoteWorkspaceBranch(customerDir, remoteBranch);
  if (!remote.ok || remote.stdout.trim() !== `${parsed.oid}\trefs/heads/${remoteBranch}`) {
    return { ok: true, synced: false };
  }
  return { ok: true, synced: true, commit: parsed.oid };
}

export async function workspaceCommitIsRemoteHead(customerDir: string, repository: string, commit: string): Promise<boolean> {
  if (!/^[a-f0-9]{40}$/u.test(commit) || !isTrustedGiteaUserCheckout(customerDir, repository)) return false;
  const branch = githubCheckpointBranch(repository) ?? "main";
  const remote = await readRemoteWorkspaceBranch(customerDir, branch);
  return remote.ok && remote.stdout.trim() === `${commit}\trefs/heads/${branch}`;
}

export async function readWorkspaceManifestAtCommit(customerDir: string, commit: string): Promise<string | null> {
  if (!/^[a-f0-9]{40}$/u.test(commit)) throw new Error("Workspace manifest requires an exact Git commit");
  const tree = await runGit(customerDir, ["ls-tree", commit, "--", MANIFEST_OBJECT_SUFFIX]);
  if (!tree.ok) throw new Error("Workspace manifest tree could not be read");
  if (tree.stdout === "") return null;
  const blob = /^100(?:644|755) blob ([a-f0-9]{40})\t\.files\/manifest\.json\n$/u.exec(tree.stdout)?.[1];
  if (!blob) throw new Error("Workspace manifest is not a regular Git blob");
  const contents = await runGit(customerDir, ["cat-file", "blob", blob]);
  if (!contents.ok) throw new Error("Workspace manifest blob could not be read");
  return contents.stdout;
}

function parsePorcelainV2CleanBranch(stdout: string): { oid: string; head: string; upstream: string } | null {
  let oid = "";
  let head = "";
  let upstream = "";
  let ab = "";
  for (const record of stdout.split(NUL)) {
    if (!record) continue;
    if (!record.startsWith("# ")) return null;
    if (record.startsWith("# branch.oid ")) oid = record.slice("# branch.oid ".length);
    else if (record.startsWith("# branch.head ")) head = record.slice("# branch.head ".length);
    else if (record.startsWith("# branch.upstream ")) upstream = record.slice("# branch.upstream ".length);
    else if (record.startsWith("# branch.ab ")) ab = record.slice("# branch.ab ".length);
  }
  if (!FULL_COMMIT_HASH.test(oid) || !head || head === "(detached)" || !upstream || ab !== "+0 -0") {
    return null;
  }
  return { oid, head, upstream };
}

async function prepareWorkspaceCommit(
  customerDir: string,
  options: CommitAndPushOptions,
): Promise<{ ok: true; commitOptions: Parameters<typeof gitCommit>[1] } | GitFailure> {
  const bound = requireCheckoutRepository(customerDir, options.repository);
  if (!bound.ok) return bound;
  if (!options.beforeCommit) return { ok: true, commitOptions: options };
  const prepared = await options.beforeCommit();
  if (!prepared.ok) return prepared;
  return { ok: true, commitOptions: prepared.excludePaths?.length ? { ...options, excludePaths: prepared.excludePaths } : options };
}

function describeGitError(err: WorkspaceGitError): string {
  switch (err.code) {
    case "GIT_FAILED":
      return `git failed (status ${err.status})`;
    case "TIMEOUT":
      return "git push timed out";
    case "NOT_A_REPO":
      return "not a git repository";
    case "WORKSPACE_BUSY":
      return "workspace is busy";
    default:
      return err.code;
  }
}

export interface WorkspaceGitBranchEntry {
  name: string;
  current: boolean;
}

export async function gitBranches(
  customerDir: string,
): Promise<{ ok: true; entries: WorkspaceGitBranchEntry[] } | { ok: false; error: WorkspaceGitError }> {
  const r = await runGit(customerDir, [
    "branch",
    "--list",
    "--format=%(refname:short)\t%(HEAD)",
  ]);
  if (!r.ok) return r;
  return { ok: true, entries: parseBranchList(r.stdout) };
}

export async function gitCheckout(
  customerDir: string,
  options: { branch: string; create?: boolean },
): Promise<{ ok: true } | { ok: false; error: WorkspaceGitError }> {
  const branch = options.branch;
  const checkpoint = checkpointBranch(customerDir);
  if (checkpoint && (options.create || branch !== checkpoint)) {
    return { ok: false, error: { code: "INTERNAL", message: `Project checkpoint requires branch ${checkpoint}` } };
  }
  if (!branch || branch.length > 250 || branch.startsWith("-")) {
    return {
      ok: false,
      error: { code: "INTERNAL", message: "branch name empty, too long, or leading-dash" },
    };
  }

  const args: string[] = options.create
    ? ["switch", "-c", branch]
    : ["switch", "--", branch];
  const r = await runGit(customerDir, args);
  if (!r.ok) return r;
  return { ok: true };
}

const GITHUB_PUBLISH_REQUIRED = "GitHub project changes must be published through a pull request";

async function assertCheckpointBranch(cwd: string, branch: string): Promise<{ ok: true } | GitFailure> {
  const current = await runGit(cwd, ["branch", "--show-current"]);
  if (!current.ok) return current;
  return current.stdout.trim() === branch
    ? { ok: true }
    : { ok: false, error: { code: "INTERNAL", message: `Project checkpoint requires branch ${branch}` } };
}

export async function gitPush(
  customerDir: string,
  options: { branch?: string; setUpstream?: boolean; commit?: string; repository: CheckoutRepository },
): Promise<{ ok: true } | { ok: false; error: WorkspaceGitError }> {
  const bound = requireCheckoutRepository(customerDir, options.repository);
  if (!bound.ok) return bound;
  if (isTrustedGithubUserCheckout(customerDir)) {
    return { ok: false, error: { code: "INTERNAL", message: GITHUB_PUBLISH_REQUIRED } };
  }
  const checkpoint = checkpointBranch(customerDir);
  if (checkpoint) {
    if (options.branch && options.branch !== checkpoint) {
      return { ok: false, error: { code: "INTERNAL", message: `Project checkpoint requires branch ${checkpoint}` } };
    }
    const checked = await assertCheckpointBranch(customerDir, checkpoint);
    if (!checked.ok) return checked;
    return pushWorkspaceBranch(customerDir, { branch: checkpoint, ...(options.commit ? { commit: options.commit } : {}) });
  }
  const { branch, setUpstream, commit } = options;
  return pushWorkspaceBranch(customerDir, { branch, setUpstream, commit });
}

async function pushWorkspaceBranch(
  customerDir: string,
  options: { branch?: string; setUpstream?: boolean; commit?: string },
): Promise<{ ok: true } | GitFailure> {
  const { branch, commit, setUpstream } = options;
  if (commit !== undefined && (!branch || !FULL_COMMIT_HASH.test(commit))) {
    return { ok: false, error: { code: "INTERNAL", message: "pinned push requires a branch and a full commit hash" } };
  }
  if (branch && !setUpstream) return pushTrackedWorkspaceBranch(customerDir, branch, commit);
  const args = branch
    ? ["push", "--set-upstream", END_OF_OPTIONS, "origin", `HEAD:refs/heads/${branch}`]
    : ["push", END_OF_OPTIONS];
  const pushed = await runGit(customerDir, args, {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
  if (!pushed.ok) return pushed;
  if (branch && commit) {
    const remote = await readRemoteWorkspaceBranch(customerDir, branch);
    if (!remote.ok) return remote;
    if (remote.stdout.trim() !== `${commit}\trefs/heads/${branch}`) {
      return { ok: false, error: { code: "INTERNAL", message: "initial push did not publish the pinned commit" } };
    }
  }
  return { ok: true };
}

function readRemoteWorkspaceBranch(customerDir: string, branch: string) {
  return runGit(customerDir, ["ls-remote", END_OF_OPTIONS, "origin", `refs/heads/${branch}`], {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
}

async function pushTrackedWorkspaceBranch(customerDir: string, branch: string, commit?: string): Promise<{ ok: true } | GitFailure> {
  const head = commit === undefined ? await runGit(customerDir, ["rev-parse", "HEAD"]) : { ok: true as const, stdout: commit };
  if (!head.ok) return head;
  const remote = await readRemoteWorkspaceBranch(customerDir, branch);
  if (!remote.ok) return remote;
  const sha = head.stdout.trim();
  if (/^[a-f0-9]{40}(?:[a-f0-9]{24})?$/u.test(sha) && remote.stdout.trim() === `${sha}\trefs/heads/${branch}`) return { ok: true };
  const pushed = await runGit(customerDir, ["push", END_OF_OPTIONS, "origin", `${commit ?? "HEAD"}:refs/heads/${branch}`], {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
  return pushed.ok ? { ok: true } : pushed;
}

interface WorkspacePushTarget {
  branch: string;
  setUpstream: boolean;
}

type GitFailure = { ok: false; error: WorkspaceGitError };
type WorkspacePushPreparation =
  | { ok: true; target: WorkspacePushTarget }
  | GitFailure;

async function prepareCheckpointPush(cwd: string, branch: string): Promise<WorkspacePushPreparation> {
  const remote = `refs/remotes/origin/${branch}`;
  const fetched = await runGit(cwd, ["fetch", "--no-tags", "--no-recurse-submodules", "origin", `+refs/heads/${branch}:${remote}`], {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
  if (!fetched.ok) return fetched;
  const behind = await runGit(cwd, ["merge-base", "--is-ancestor", "HEAD", remote]);
  if (behind.ok) {
    const merged = await runGit(cwd, ["merge", "--ff-only", remote]);
    if (!merged.ok) return merged;
  } else if (behind.error.code !== "GIT_FAILED" || behind.error.status !== 1) {
    return behind;
  }
  return { ok: true, target: { branch, setUpstream: false } };
}

export async function gitPreparePush(
  customerDir: string,
  options: { author: CommitAuthor; repository: CheckoutRepository },
): Promise<WorkspacePushPreparation> {
  const bound = requireCheckoutRepository(customerDir, options.repository);
  if (!bound.ok) return bound;
  const branchResult = await runGit(customerDir, ["branch", "--show-current"]);
  if (!branchResult.ok) return branchResult;
  const branch = branchResult.stdout.trim();
  if (!branch) {
    return {
      ok: false,
      error: { code: "INTERNAL", message: "cannot push a detached workspace HEAD" },
    };
  }

  const upstreamResult = await readOriginUpstream(customerDir, branch);
  if (!upstreamResult.ok) return upstreamResult;
  if (!upstreamResult.branch) {
    return prepareUntrackedBranchPush(customerDir, {
      author: options.author,
      branch,
    });
  }
  const syncResult = await gitRebaseOntoRemoteBranch(customerDir, {
    author: options.author,
    branch: upstreamResult.branch,
  });
  if (!syncResult.ok) return syncResult;
  return {
    ok: true,
    target: { branch: upstreamResult.branch, setUpstream: false },
  };
}

async function readOriginUpstream(
  customerDir: string,
  branch: string,
): Promise<{ ok: true; branch: string | null } | GitFailure> {
  const remoteConfig = await runGit(customerDir, [
    "config",
    "--get",
    `branch.${branch}.remote`,
  ]);
  const mergeConfig = await runGit(customerDir, [
    "config",
    "--get",
    `branch.${branch}.merge`,
  ]);
  const remoteMissing = gitConfigIsMissing(remoteConfig);
  const mergeMissing = gitConfigIsMissing(mergeConfig);
  if (remoteMissing && mergeMissing) return { ok: true, branch: null };
  if (remoteMissing || mergeMissing) {
    return {
      ok: false,
      error: { code: "INTERNAL", message: `incomplete upstream configuration for ${branch}` },
    };
  }
  if (!remoteConfig.ok) return remoteConfig;
  if (!mergeConfig.ok) return mergeConfig;
  const remote = remoteConfig.stdout.trim();
  const mergeRef = mergeConfig.stdout.trim();
  if (remote !== "origin" || !mergeRef.startsWith("refs/heads/")) {
    return {
      ok: false,
      error: { code: "INTERNAL", message: `unsupported upstream for ${branch}` },
    };
  }
  return { ok: true, branch: mergeRef.slice("refs/heads/".length) };
}

async function prepareUntrackedBranchPush(
  customerDir: string,
  options: { author: CommitAuthor; branch: string },
): Promise<WorkspacePushPreparation> {
  const remoteBranchResult = await runGit(
    customerDir,
    [
      "ls-remote",
      "--exit-code",
      "--heads",
      END_OF_OPTIONS,
      "origin",
      `refs/heads/${options.branch}`,
    ],
    { timeoutMs: GIT_PUSH_TIMEOUT_MS },
  );
  if (remoteBranchResult.ok) {
    const syncResult = await gitRebaseOntoRemoteBranch(customerDir, {
      author: options.author,
      branch: options.branch,
    });
    if (!syncResult.ok) return syncResult;
  } else if (!remoteBranchIsMissing(remoteBranchResult)) {
    return remoteBranchResult;
  }
  if (!remoteBranchResult.ok && userGitIdentity(customerDir)?.projectSlug) {
    const related = await requireSharedRemoteHeadHistory(customerDir);
    if (!related.ok) return related;
  }
  return {
    ok: true,
    target: { branch: options.branch, setUpstream: false },
  };
}

function remoteBranchIsMissing(result: GitFailure): boolean {
  return result.error.code === "GIT_FAILED" && result.error.status === 2;
}

function gitConfigIsMissing(
  result: GitRunOk | { ok: false; error: WorkspaceGitError },
): boolean {
  return !result.ok && result.error.code === "GIT_FAILED" && result.error.status === 1;
}

async function requireSharedRemoteHeadHistory(cwd: string): Promise<{ ok: true } | GitFailure> {
  const advertised = await runGit(cwd, ["ls-remote", "--exit-code", END_OF_OPTIONS, "origin", "HEAD"], {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
  if (!advertised.ok) return remoteBranchIsMissing(advertised) ? { ok: true } : advertised;
  const fetched = await runGit(cwd, ["fetch", "--no-tags", END_OF_OPTIONS, "origin", "HEAD"], {
    timeoutMs: GIT_PUSH_TIMEOUT_MS,
  });
  if (!fetched.ok) return fetched;
  return requireSharedProjectHistory(cwd, "FETCH_HEAD");
}

async function requireSharedProjectHistory(cwd: string, remote: string): Promise<{ ok: true } | GitFailure> {
  const ancestor = await runGit(cwd, ["merge-base", "HEAD", remote]);
  if (ancestor.ok) return { ok: true };
  if (ancestor.error.code === "GIT_FAILED" && ancestor.error.status === 1) {
    return { ok: false, error: { code: "INTERNAL", message: "project checkout and remote branch have no shared Git history" } };
  }
  return ancestor;
}

async function gitRebaseOntoRemoteBranch(
  customerDir: string,
  options: { author: CommitAuthor; branch: string },
): Promise<{ ok: true } | { ok: false; error: WorkspaceGitError }> {
  const fetchResult = await runGit(
    customerDir,
    [
      "fetch",
      "--no-tags",
      END_OF_OPTIONS,
      "origin",
      `+refs/heads/${options.branch}:refs/remotes/origin/${options.branch}`,
    ],
    { timeoutMs: GIT_PUSH_TIMEOUT_MS },
  );
  if (!fetchResult.ok) return fetchResult;
  if (userGitIdentity(customerDir)?.projectSlug) {
    const related = await requireSharedProjectHistory(customerDir, `origin/${options.branch}`);
    if (!related.ok) return related;
  }

  const rebaseResult = await runGit(
    customerDir,
    [
      "-c", `user.name=${options.author.name}`,
      "-c", `user.email=${options.author.email}`,
      "rebase", END_OF_OPTIONS, `origin/${options.branch}`,
    ],
    { timeoutMs: GIT_COMMIT_TIMEOUT_MS },
  );
  if (rebaseResult.ok) return { ok: true };
  const resolution = await resolveDuplicateAssetUpload(customerDir, options.author);
  if (resolution?.ok) return { ok: true };

  const abortResult = await runGit(
    customerDir,
    ["rebase", "--abort"],
    { timeoutMs: GIT_COMMIT_TIMEOUT_MS },
  );
  if (!abortResult.ok) {
    return {
      ok: false,
      error: {
        code: "INTERNAL",
        message: `git rebase failed and abort failed: ${describeGitError(abortResult.error)}`,
      },
    };
  }
  return rebaseResult;
}

const ASSET_MANIFEST = ".files/manifest.json";

async function hasRegularManifestConflict(cwd: string): Promise<boolean> {
  const conflicts = await runGit(cwd, ["ls-files", "--unmerged", "-z"]);
  if (!conflicts.ok) return false;
  const rows = conflicts.stdout.split(NUL).filter(Boolean);
  if (rows.length < 2 || rows.length > 3) return false;
  const stages = rows.map((row) => /^100644 [a-f0-9]{40,64} ([123])\t\.files\/manifest\.json$/u.exec(row)?.[1]);
  if (stages.some((stage) => !stage) || !stages.includes("2") || !stages.includes("3")) return false;
  try {
    const directory = await fs.lstat(path.join(cwd, ".files"));
    const file = await fs.lstat(path.join(cwd, ASSET_MANIFEST));
    return directory.isDirectory() && !directory.isSymbolicLink() && file.isFile() && !file.isSymbolicLink();
  } catch {
    return false;
  }
}

async function resolveDuplicateAssetUpload(cwd: string, author: CommitAuthor): Promise<GitRunOk | null> {
  const identity = userGitIdentity(cwd);
  if (!identity || path.relative(identity.usersRoot, cwd).split(path.sep).length !== 3) return null;
  if (!await hasRegularManifestConflict(cwd)) return null;
  const remote = await runGit(cwd, ["show", `:2:${ASSET_MANIFEST}`]);
  const local = await runGit(cwd, ["show", `:3:${ASSET_MANIFEST}`]);
  const prefix = `customers/${identity.slug}/projects/${identity.repoName}`;
  if (!remote.ok || !local.ok || !isDuplicateAssetUpload(remote.stdout, local.stdout, prefix)) return null;
  const checkout = await runGit(cwd, ["checkout", "--ours", "--", ASSET_MANIFEST]);
  if (!checkout.ok) return null;
  const add = await runGit(cwd, ["add", "--", ASSET_MANIFEST]);
  if (!add.ok) return null;
  const staged = await runGit(cwd, ["diff", "--cached", "--quiet"]);
  const command = staged.ok ? "--skip" : "--continue";
  if (!staged.ok && (staged.error.code !== "GIT_FAILED" || staged.error.status !== 1)) return null;
  const continued = await runGit(cwd, [
    "-c", `user.name=${author.name}`, "-c", `user.email=${author.email}`,
    "rebase", command,
  ], { timeoutMs: GIT_COMMIT_TIMEOUT_MS, noEdit: true });
  return continued.ok ? continued : null;
}

function clampLimit(n: number): number {
  if (!Number.isFinite(n) || n < 1) return 1;
  if (n > 200) return 200;
  return Math.floor(n);
}

interface GitRunOk {
  ok: true;
  stdout: string;
  stderr: string;
}

export const WORKSPACE_GIT_HARDENING_PINS: ReadonlyArray<string> = [
  "-c", "core.symlinks=false",
  "-c", "core.fsmonitor=",
  "-c", "core.pager=cat",
  "-c", "core.hooksPath=/dev/null",
  "-c", "credential.helper=",
  "-c", "commit.gpgSign=false",
  "-c", "tag.gpgSign=false",
  "-c", "gpg.program=/bin/false",
  "-c", "http.followRedirects=false",
  "-c", "protocol.allow=never",
  "-c", "protocol.http.allow=always",
  "-c", "protocol.https.allow=always",
  "-c", "protocol.file.allow=never",
  "-c", "protocol.ext.allow=never",
];

export interface WorkspaceGiteaHttpToken {
  readonly username: string;
  readonly token: string;
  readonly authorizationHeader: string;
  readonly remoteBaseUrl: string;
  readonly expiresAt: number;
  readonly scopes?: readonly string[];
}

const SAFE_AUTH_HEADER_RE = /^(?:Basic|Bearer) \S+$/u;
const WORKSPACE_HTTP_TOKEN_REFRESH_MARGIN_MS = 30_000;
const WORKSPACE_HTTP_TOKEN_MIN_REMAINING_MS = 5_000;
const WORKSPACE_NETWORK_GIT_COMMANDS = new Set(["push", "fetch", "pull", "clone", "ls-remote"]);

function hasAsciiControlChar(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

function isSafeAuthHeader(value: string): boolean {
  return !hasAsciiControlChar(value) && SAFE_AUTH_HEADER_RE.test(value);
}

function stripTrailingSlashes(value: string): string {
  let end = value.length;
  while (end > 0 && value.charCodeAt(end - 1) === 47) end -= 1;
  return value.slice(0, end);
}

function isNonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.length > 0;
}

function defaultWorkspaceGiteaUrl(env: NodeJS.ProcessEnv): string {
  const namespace = env.K8S_NAMESPACE?.trim() || "octogee";
  return `http://octogee-gitea-http.${namespace}.svc.cluster.local:3000`;
}

export function workspaceGiteaHttpOrigin(env: NodeJS.ProcessEnv = process.env): string {
  const candidate = stripTrailingSlashes(
    env.GITEA_URL?.trim() || env.GIT_API_URL?.trim() || defaultWorkspaceGiteaUrl(env),
  );
  const raw = candidate.endsWith("/api/v1") ? stripTrailingSlashes(candidate.slice(0, -"/api/v1".length)) : candidate;
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error("invalid workspace Gitea HTTP URL configuration");
  }
  if ((parsed.protocol !== "http:" && parsed.protocol !== "https:") || parsed.username || parsed.password) {
    throw new Error("invalid workspace Gitea HTTP URL configuration");
  }
  return parsed.origin;
}

function parseWorkspaceGiteaOriginOnly(raw: string): string {
  if (hasAsciiControlChar(raw)) {
    throw new Error("workspace gitea http-token remoteBaseUrl contains control characters");
  }
  let parsed: URL;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error("workspace gitea http-token remoteBaseUrl is invalid");
  }
  if (
    (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
    parsed.username.length > 0 ||
    parsed.password.length > 0 ||
    parsed.pathname !== "/" ||
    parsed.search.length > 0 ||
    parsed.hash.length > 0
  ) {
    throw new Error("workspace gitea http-token remoteBaseUrl must be an origin-only http(s) URL");
  }
  return parsed.origin;
}

function parseWorkspaceGiteaTokenScopes(raw: unknown): readonly string[] | undefined {
  if (raw === undefined) return undefined;
  if (!Array.isArray(raw) || raw.some((item) => !isNonEmptyString(item) || hasAsciiControlChar(item))) {
    throw new Error("workspace gitea http-token response contains invalid scopes");
  }
  return [...raw];
}

function workspaceGiteaHttpTokenIsReadOnly(token: WorkspaceGiteaHttpToken | null | undefined): boolean {
  if (!token?.scopes || token.scopes.length === 0) return false;
  return !token.scopes.some((scope) => scope === "write:repository" || scope === "all");
}

function parseWorkspaceGiteaHttpToken(value: unknown): WorkspaceGiteaHttpToken {
  if (!value || typeof value !== "object" || Array.isArray(value)) {
    throw new Error("workspace gitea http-token response is malformed");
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
    throw new Error("workspace gitea http-token response missing required fields");
  }
  if (hasAsciiControlChar(username) || hasAsciiControlChar(token) || !isSafeAuthHeader(authorizationHeader)) {
    throw new Error("workspace gitea http-token response contains forbidden characters");
  }
  const parsedScopes = parseWorkspaceGiteaTokenScopes(scopes);
  return {
    username,
    token,
    authorizationHeader,
    remoteBaseUrl: parseWorkspaceGiteaOriginOnly(remoteBaseUrl),
    expiresAt,
    ...(parsedScopes ? { scopes: parsedScopes } : {}),
  };
}

export function workspaceGiteaHttpCredentialEnv(
  token: Pick<WorkspaceGiteaHttpToken, "authorizationHeader" | "remoteBaseUrl"> | null | undefined,
): Record<string, string> | undefined {
  if (!token) return undefined;
  if (!isSafeAuthHeader(token.authorizationHeader)) {
    throw new Error("workspace gitea http-token authorizationHeader contains forbidden characters");
  }
  const origin = parseWorkspaceGiteaOriginOnly(token.remoteBaseUrl);
  return {
    GIT_CONFIG_COUNT: "2",
    GIT_CONFIG_KEY_0: `http.${origin}.extraHeader`,
    GIT_CONFIG_VALUE_0: `Authorization: ${token.authorizationHeader}`,
    GIT_CONFIG_KEY_1: "http.followRedirects",
    GIT_CONFIG_VALUE_1: "false",
  };
}

const workspaceHttpTokenCache = new Map<string, WorkspaceGiteaHttpToken>();
const workspaceInFlightHttpTokens = new Map<string, Promise<WorkspaceGiteaHttpToken>>();
const workspaceHttpTokenGenerations = new Map<string, number>();

export function seedWorkspaceGiteaHttpToken(slug: string, token: WorkspaceGiteaHttpToken): void {
  workspaceHttpTokenCache.set(slug, parseWorkspaceGiteaHttpToken(token));
}

export function clearWorkspaceGiteaHttpTokenCache(slug?: string): void {
  if (slug !== undefined) {
    workspaceHttpTokenGenerations.set(slug, (workspaceHttpTokenGenerations.get(slug) ?? 0) + 1);
    workspaceHttpTokenCache.delete(slug);
    workspaceInFlightHttpTokens.delete(slug);
    return;
  }
  for (const key of new Set([...workspaceHttpTokenCache.keys(), ...workspaceInFlightHttpTokens.keys()])) {
    workspaceHttpTokenGenerations.set(key, (workspaceHttpTokenGenerations.get(key) ?? 0) + 1);
  }
  workspaceHttpTokenCache.clear();
  workspaceInFlightHttpTokens.clear();
}

function workspaceGiteaTokenBrokerBaseUrl(env: NodeJS.ProcessEnv = process.env): string | null {
  const raw = (
    env.GITEA_ADMIN_BROKER_URL ||
    env.GATEWAY_EDGE_INTERNAL_URL ||
    env.OCTOGEE_API_URL ||
    env.FLEET_BROKER_URL ||
    ""
  ).trim();
  return raw ? stripTrailingSlashes(raw) : null;
}

function readCachedWorkspaceHttpToken(
  slug: string,
  now: number,
  marginMs: number,
  evictExpired: boolean,
): WorkspaceGiteaHttpToken | null {
  const cached = workspaceHttpTokenCache.get(slug);
  if (!cached) return null;
  if (now < cached.expiresAt - marginMs) return cached;
  if (evictExpired && now >= cached.expiresAt - WORKSPACE_HTTP_TOKEN_MIN_REMAINING_MS) {
    workspaceHttpTokenCache.delete(slug);
  }
  return null;
}

function fetchWorkspaceGiteaHttpToken(
  base: string,
  slug: string,
  generation: number,
  fetchImpl?: typeof fetch,
): Promise<WorkspaceGiteaHttpToken> {
  const pending = internalFetch(
    `${base}/internal/gitea/http-token`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ slug }),
    },
    fetchImpl ? { fetchImpl } : undefined,
  ).then(async (resp) => {
    if (!resp.ok) {
      const text = (await resp.text().catch(() => "")).slice(0, 200);
      throw new Error(`workspace gitea http-token failed: HTTP ${resp.status} ${text}`);
    }
    const issued = parseWorkspaceGiteaHttpToken(await resp.json());
    if (
      workspaceInFlightHttpTokens.get(slug) === pending &&
      (workspaceHttpTokenGenerations.get(slug) ?? 0) === generation
    ) {
      workspaceHttpTokenCache.set(slug, issued);
    }
    return issued;
  }).finally(() => {
    if (workspaceInFlightHttpTokens.get(slug) === pending) {
      workspaceInFlightHttpTokens.delete(slug);
    }
  });
  return pending;
}

async function joinInFlightWorkspaceHttpToken(
  slug: string,
  existing: Promise<WorkspaceGiteaHttpToken>,
  opts: { forceRefresh?: boolean; requireWrite?: boolean },
): Promise<WorkspaceGiteaHttpToken | null> {
  if (!opts.forceRefresh && !opts.requireWrite) return existing;
  const resolved = await existing.catch(() => null);
  if (!opts.forceRefresh && resolved && !workspaceGiteaHttpTokenIsReadOnly(resolved)) {
    return resolved;
  }
  const afterExisting = workspaceInFlightHttpTokens.get(slug);
  if (!opts.forceRefresh && afterExisting && afterExisting !== existing) {
    return afterExisting;
  }
  return null;
}

export async function resolveWorkspaceGiteaHttpTokenForSlug(
  slug: string,
  opts: { now?: number; forceRefresh?: boolean; requireWrite?: boolean; fetchImpl?: typeof fetch } = {},
): Promise<WorkspaceGiteaHttpToken | null> {
  if (!isSafeSlug(slug)) return null;
  const now = opts.now ?? Date.now();
  if (!opts.forceRefresh) {
    const fresh = readCachedWorkspaceHttpToken(slug, now, WORKSPACE_HTTP_TOKEN_REFRESH_MARGIN_MS, true);
    if (fresh && !(opts.requireWrite && workspaceGiteaHttpTokenIsReadOnly(fresh))) return fresh;
  }
  const base = workspaceGiteaTokenBrokerBaseUrl();
  if (!base) {
    return readCachedWorkspaceHttpToken(slug, now, WORKSPACE_HTTP_TOKEN_MIN_REMAINING_MS, false);
  }
  const existing = workspaceInFlightHttpTokens.get(slug);
  if (existing) {
    const joined = await joinInFlightWorkspaceHttpToken(slug, existing, opts);
    if (joined) return joined;
  }
  const generation = workspaceHttpTokenGenerations.get(slug) ?? 0;
  const pending = fetchWorkspaceGiteaHttpToken(base, slug, generation, opts.fetchImpl);
  workspaceInFlightHttpTokens.set(slug, pending);
  return pending;
}

export async function resolveWorkspaceGiteaHttpToken(
  cwd: string,
  opts: { now?: number; forceRefresh?: boolean; requireWrite?: boolean; fetchImpl?: typeof fetch } = {},
): Promise<WorkspaceGiteaHttpToken | null> {
  const identity = userGitIdentity(cwd);
  if (!identity || isTrustedGithubUserCheckout(cwd)) return null;
  return resolveWorkspaceGiteaHttpTokenForSlug(identity.slug, opts);
}

function redactGitStderrSecrets(text: string): string {
  return text
    .replace(/x-access-token:[^\s@]+/g, "x-access-token:***")
    .replace(/\bBasic [A-Za-z0-9+/=]+/g, "Basic ***")
    .replace(/\bBearer [^\s"'|]+/g, "Bearer ***");
}

export const WORKSPACE_GIT_HARDENING_ENV: Readonly<Record<string, string>> = {
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_CONFIG_SYSTEM: "/dev/null",
  GIT_CONFIG_GLOBAL: "/dev/null",
  GIT_TERMINAL_PROMPT: "0",
  GIT_ASKPASS: "/bin/false",
  SSH_ASKPASS: "/bin/false",
  GIT_EDITOR: "/bin/false",
  GIT_SEQUENCE_EDITOR: "/bin/false",
  GIT_PAGER: "cat",
  GIT_PROTOCOL_FROM_USER: "0",
  GIT_OPTIONAL_LOCKS: "0",
};

const UNSAFE_LOCAL_CONFIG_PREFIXES = [
  "alias.", "credential.", "diff.", "filter.", "http.", "https.",
  "include.", "includeif.", "merge.", "protocol.", "url.",
];
const UNSAFE_LOCAL_CONFIG_KEYS = new Set([
  "core.askpass", "core.editor", "core.fsmonitor", "core.gitproxy",
  "core.hookspath", "core.pager", "core.sshcommand", "core.worktree",
  "extensions.worktreeconfig", "gpg.program", "sequence.editor", "ssh.variant",
]);

function isUnsafeLocalConfigKey(key: string): boolean {
  const normalized = key.toLowerCase();
  return UNSAFE_LOCAL_CONFIG_KEYS.has(normalized)
    || UNSAFE_LOCAL_CONFIG_PREFIXES.some((prefix) => normalized.startsWith(prefix));
}

interface UserGitIdentity {
  usersRoot: string;
  slug: string;
  repoName: string;
  projectSlug: string | null;
  metadataDir: string;
}

function userGitIdentity(cwd: string): UserGitIdentity | null {
  const usersRoot = path.resolve(
    process.env.CUSTOMERS_DIR ?? "/home/node/.openclaw/customers",
  );
  const relative = path.relative(usersRoot, path.resolve(cwd));
  if (!relative || relative.startsWith(`..${path.sep}`) || path.isAbsolute(relative)) return null;
  const parts = relative.split(path.sep);
  const metadataRoot = path.join(path.dirname(usersRoot), "git-metadata");
  const slug = parts[0] ?? "";
  if (!isSafeSlug(slug)) return null;
  if (parts.length === 1) {
    return {
      usersRoot,
      slug,
      repoName: "workspace",
      projectSlug: null,
      metadataDir: path.join(metadataRoot, slug, "workspace.git"),
    };
  }
  const projectSlug = parts[2] ?? "";
  if (parts.length === 3 && parts[1] === "projects" && isSafeSlug(projectSlug)) {
    return {
      usersRoot,
      slug,
      repoName: projectSlug,
      projectSlug,
      metadataDir: path.join(metadataRoot, slug, "projects", `${projectSlug}.git`),
    };
  }
  return null;
}

export function userGitMetadataDir(cwd: string): string | null {
  return userGitIdentity(cwd)?.metadataDir ?? null;
}

export function trustedWorkspaceGitDir(cwd: string): string {
  return userGitMetadataDir(cwd) ?? path.join(cwd, ".git");
}

export function workspaceMutationLeaseGitDir(cwd: string): string {
  const identity = userGitIdentity(cwd);
  if (!identity || identity.repoName === "workspace") return trustedWorkspaceGitDir(cwd);
  return projectMutationLeaseGitDir(cwd, identity.usersRoot)!;
}

export async function runWorkspaceGitMutation<T>(
  cwd: string,
  work: () => Promise<T>,
): Promise<{ ok: true; result: T } | { ok: false; error: WorkspaceGitError }> {
  const lease = acquireWorkspaceMutationLeaseSync({
    workspaceDir: cwd,
    gitDir: workspaceMutationLeaseGitDir(cwd),
  });
  if (!lease) return { ok: false, error: { code: "WORKSPACE_BUSY", cwd } };
  try {
    return { ok: true, result: await work() };
  } finally {
    lease.release();
  }
}

export function workspaceGitCommandArgs(
  cwd: string,
  args: ReadonlyArray<string>,
  callerGithubCredential = false,
): string[] {
  return [
    ...WORKSPACE_GIT_HARDENING_PINS,
    ...(callerGithubCredential
      ? [
          "-c",
          githubCredentialHelper(),
        ]
      : []),
    "--git-dir",
    trustedWorkspaceGitDir(cwd),
    "--work-tree",
    cwd,
    ...args,
  ];
}

function githubCredentialHelper(): string {
  const secretField = ["pass", "word"].join("");
  return `credential.https://github.com.helper=!f() { test "$1" = get || exit 0; printf '%s\\n' username=x-access-token ${secretField}="$OCTOGEE_GITHUB_TOKEN"; }; f`;
}

const STRIPPED_AMBIENT_GIT_ENV_KEYS = new Set([
  "GH_TOKEN",
  "GITHUB_TOKEN",
  "GH_ENTERPRISE_TOKEN",
  "GITHUB_ENTERPRISE_TOKEN",
  "OCTOGEE_GITHUB_TOKEN",
  "GIT_SSH",
  "GIT_SSH_COMMAND",
  "GIT_CONFIG",
  "GIT_CONFIG_COUNT",
  "GIT_CONFIG_PARAMETERS",
]);
const GIT_CONFIG_INDEXED_ENV_RE = /^GIT_CONFIG_(?:KEY|VALUE)_\d+$/u;

function stripAmbientGitEnvironment(environment: NodeJS.ProcessEnv): void {
  for (const key of Object.keys(environment)) {
    if (STRIPPED_AMBIENT_GIT_ENV_KEYS.has(key) || GIT_CONFIG_INDEXED_ENV_RE.test(key)) {
      delete environment[key];
    }
  }
}

function resolveCachedGiteaTokenForEnv(
  cwd: string | undefined,
  githubToken: string | undefined,
): WorkspaceGiteaHttpToken | null {
  if (!cwd || githubToken) return null;
  const identity = userGitIdentity(cwd);
  if (!identity) return null;
  return readCachedWorkspaceHttpToken(identity.slug, Date.now(), WORKSPACE_HTTP_TOKEN_MIN_REMAINING_MS, false);
}

export function workspaceGitEnvironment(
  source: NodeJS.ProcessEnv = process.env,
  cwd?: string,
  githubToken?: string,
  giteaToken?: Pick<WorkspaceGiteaHttpToken, "authorizationHeader" | "remoteBaseUrl"> | null,
): NodeJS.ProcessEnv {
  const environment = { ...source, ...WORKSPACE_GIT_HARDENING_ENV };
  stripAmbientGitEnvironment(environment);
  if (githubToken) {
    environment.OCTOGEE_GITHUB_TOKEN = githubToken;
  }
  const effectiveGiteaToken = giteaToken ?? resolveCachedGiteaTokenForEnv(cwd, githubToken);
  const giteaEnv = workspaceGiteaHttpCredentialEnv(effectiveGiteaToken);
  if (giteaEnv) {
    Object.assign(environment, giteaEnv);
  }
  return environment;
}

export function isTrustedGithubUserCheckout(cwd: string): boolean {
  const identity = userGitIdentity(cwd);
  if (!identity) return false;
  const receipt = `${identity.metadataDir}.octogee-trusted-v3`;
  try {
    const metadataStat = lstatSync(identity.metadataDir);
    if (!metadataStat.isDirectory()) return false;
    const receiptContents = readGitMetadataText(receipt, 1024);
    if (receiptContents === null) return false;
    return expectedUserRemoteUrl(cwd, receiptContents)
      ?.startsWith("https://github.com/") === true;
  } catch {
    return false;
  }
}

export function isTrustedGiteaUserCheckout(cwd: string, repoName: string): boolean {
  const identity = userGitIdentity(cwd);
  if (!identity || !isSafeSlug(repoName)) return false;
  try {
    return giteaReceiptSource(readGitMetadataText(`${identity.metadataDir}.octogee-trusted-v3`, 1024))?.repoName === repoName;
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code === "ENOENT") return false;
    throw error;
  }
}

const GITEA_RECEIPT = /^octogee-customer-git-v3\ngitea:([^@\n]+)(?:@([1-9]\d{0,15}))?\n$/u;

function giteaReceiptSource(receipt: string | null): { repoName: string; repositoryId: number | null } | null {
  const match = GITEA_RECEIPT.exec(receipt ?? "");
  if (!match) return null;
  const repositoryId = match[2] === undefined ? null : Number(match[2]);
  if (repositoryId !== null && !Number.isSafeInteger(repositoryId)) return null;
  return { repoName: match[1], repositoryId };
}

function requireCheckoutRepository(cwd: string, repository: CheckoutRepository): { ok: true } | GitFailure {
  const identity = userGitIdentity(cwd);
  if (repository.kind === "workspace") {
    if (identity?.projectSlug) {
      return { ok: false, error: { code: "INTERNAL", message: "a project checkout cannot be written as the workspace repository" } };
    }
    return { ok: true };
  }
  const receipt = identity ? readGitMetadataText(`${identity.metadataDir}.octogee-trusted-v3`, 1024) : null;
  const source = giteaReceiptSource(receipt);
  const expected = repository.kind === "repository" ? repository.id : null;
  if (repository.kind === "repository" && !source) {
    return { ok: false, error: { code: "INTERNAL", message: "repository binding requires a canonical Gitea checkout" } };
  }
  const recorded = source?.repositoryId ?? null;
  if (recorded === expected) return { ok: true };
  return { ok: false, error: { code: "REPOSITORY_MISMATCH", cwd, expected, recorded } };
}

// eslint-disable-next-line complexity -- validates both canonical receipt grammars and their exact remote projections
function expectedUserRemoteUrl(
  cwd: string,
  receiptContents: string,
): string | null {
  const identity = userGitIdentity(cwd);
  if (!identity) return null;
  const lines = receiptContents.split("\n");
  if (lines.length !== 3 || lines[0] !== "octogee-customer-git-v3" || lines[2] !== "") {
    return null;
  }
  const source = lines[1] ?? "";
  if (source.startsWith("gitea:")) {
    const repoName = giteaReceiptSource(receiptContents)?.repoName;
    if (!repoName || !isSafeSlug(repoName)) return null;
    return `${workspaceGiteaHttpOrigin()}/${identity.slug}/${repoName}.git`;
  }
  if (source.startsWith("github:")) {
    const [owner, repo, extra] = source.slice("github:".length).split("/");
    if (!owner || !repo || extra || !isSafeSlug(owner) || !isSafeSlug(repo)) return null;
    return `https://github.com/${owner}/${repo}.git`;
  }
  return null;
}

const ORIGIN_URL = "remote.origin.url";
const ORIGIN_FETCH = "remote.origin.fetch";
export function isGithubProjectCheckpoint(cwd: string): boolean {
  return checkpointBranch(cwd) !== null;
}

function checkpointBranch(cwd: string, contents?: string): string | null {
  const identity = userGitIdentity(cwd);
  if (!identity) return null;
  const receipt = contents ?? readGitMetadataText(`${identity.metadataDir}.octogee-trusted-v3`, 1024);
  const repo = giteaReceiptSource(receipt)?.repoName;
  return repo ? githubCheckpointBranch(repo) : null;
}
const MALFORMED_REPOSITORY = "<malformed>";

async function validateTrustedMetadata(
  gitDir: string,
  metadataDir: string,
  metadataRoot: string,
): Promise<{ error: string | null; receiptContents: string }> {
  const receipt = `${metadataDir}.octogee-trusted-v3`;
  try {
    const unsafeEntry = findUnsafeGitMetadataEntry(gitDir, metadataRoot);
    if (unsafeEntry) return { error: `<unsafe-metadata:${unsafeEntry}>`, receiptContents: "" };
    const receiptContents = readGitMetadataText(receipt, 1024);
    if (receiptContents === null) return { error: "<untrusted-metadata>", receiptContents: "" };
    const objects = await fs.lstat(path.join(gitDir, "objects"));
    return {
      error: objects.isDirectory() && !objects.isSymbolicLink()
        ? null
        : "<unsafe-metadata:objects>",
      receiptContents,
    };
  } catch {
    return { error: "<untrusted-metadata>", receiptContents: "" };
  }
}

function configEntryParts(entry: string): { key: string; value: string } | null {
  const separator = entry.indexOf("\n");
  return separator < 1
    ? null
    : { key: entry.slice(0, separator), value: entry.slice(separator + 1) };
}

function validRemoteConfigEntry(key: string, value: string, expectedRemote: string): boolean {
  if (key === ORIGIN_URL) return value === expectedRemote;
  return key === ORIGIN_FETCH && value === "+refs/heads/*:refs/remotes/origin/*";
}

function unsafeBranchConfigEntry(
  entries: readonly { key: string; value: string }[],
  branch: string,
): string | null {
  let mainRemoteCount = 0;
  let mainMergeCount = 0;
  for (const { key, value } of entries) {
    if (key === `branch.${branch}.remote` && value === "origin") mainRemoteCount++;
    else if (key === `branch.${branch}.merge` && value === `refs/heads/${branch}`) mainMergeCount++;
    else return key;
  }
  const hasNoMainUpstream = mainRemoteCount === 0 && mainMergeCount === 0;
  const hasCanonicalMainUpstream = mainRemoteCount === 1 && mainMergeCount === 1;
  return hasNoMainUpstream || hasCanonicalMainUpstream ? null : `branch.${branch}`;
}

function isForbiddenLocalConfigEntry(key: string, value: string): boolean {
  return isUnsafeLocalConfigKey(key)
    || (key.toLowerCase() === "core.symlinks" && value.toLowerCase() !== "false");
}

function unsafeConfigEntry(entries: readonly string[], expectedRemote: string | null, branch: string): string | null {
  let originUrlCount = 0;
  let originFetchCount = 0;
  const mainBranchEntries: Array<{ key: string; value: string }> = [];
  for (const entry of entries) {
    const parsed = configEntryParts(entry);
    if (!parsed) return MALFORMED_REPOSITORY;
    const { key, value } = parsed;
    if (isForbiddenLocalConfigEntry(key, value)) return key;
    if (!expectedRemote) continue;
    if (key.startsWith("branch.")) {
      mainBranchEntries.push(parsed);
      continue;
    }
    if (!key.startsWith("remote.")) continue;
    if (!validRemoteConfigEntry(key, value, expectedRemote)) return key;
    if (key === ORIGIN_URL) originUrlCount++;
    else originFetchCount++;
  }
  if (!expectedRemote) return null;
  if (originUrlCount !== 1 || originFetchCount !== 1) return "remote.origin";
  return unsafeBranchConfigEntry(mainBranchEntries, branch);
}

async function unsafeLocalRepositoryConfigKey(cwd: string): Promise<string | null> {
  const gitDir = trustedWorkspaceGitDir(cwd);
  const identity = userGitIdentity(cwd);
  let receiptContents = "";
  if (identity) {
    const validation = await validateTrustedMetadata(
      gitDir, identity.metadataDir, path.join(path.dirname(identity.usersRoot), "git-metadata"),
    );
    if (validation.error) return validation.error;
    receiptContents = validation.receiptContents;
    if (expectedUserRemoteUrl(cwd, receiptContents) === null) return "<untrusted-metadata>";
  }
  const configPath = path.join(gitDir, "config");
  try {
    const stat = await fs.lstat(configPath);
    if (!stat.isFile() || stat.isSymbolicLink()) return MALFORMED_REPOSITORY;
  } catch (error) {
    const code = (error as NodeJS.ErrnoException).code;
    return code === "ENOENT" ? null : MALFORMED_REPOSITORY;
  }

  return new Promise((resolve) => {
    const chunks: Buffer[] = [];
    let child: ReturnType<typeof spawn>;
    try {
      child = spawn(
        "/usr/bin/git",
        ["config", "--file", configPath, "--null", "--list"],
        {
          cwd,
          stdio: ["ignore", "pipe", "ignore"],
          env: workspaceGitEnvironment(process.env, cwd),
        },
      );
    } catch {
      resolve(MALFORMED_REPOSITORY);
      return;
    }
    child.stdout!.on("data", (chunk: Buffer) => chunks.push(chunk));
    child.once("error", () => resolve(MALFORMED_REPOSITORY));
    child.once("close", (status) => {
      if (status !== 0) {
        resolve(MALFORMED_REPOSITORY);
        return;
      }
      const entries = Buffer.concat(chunks).toString("utf8").split(NUL).filter(Boolean);
      const expectedRemote = expectedUserRemoteUrl(cwd, receiptContents);
      resolve(unsafeConfigEntry(entries, expectedRemote, checkpointBranch(cwd, receiptContents) ?? "main"));
    });
  });
}

async function runGit(
  cwd: string,
  args: ReadonlyArray<string>,
  options: {
    timeoutMs?: number;
    githubToken?: string;
    giteaToken?: WorkspaceGiteaHttpToken | null;
    noEdit?: boolean;
    input?: string;
  } = {},
): Promise<GitRunOk | { ok: false; error: WorkspaceGitError }> {
  const timeoutMs = options.timeoutMs ?? GIT_TIMEOUT_MS;
  const unsafeConfigKey = await unsafeLocalRepositoryConfigKey(cwd);
  if (unsafeConfigKey) {
    return {
      ok: false,
      error: {
        code: "INTERNAL",
        message: `repository local config contains an unsafe key: ${unsafeConfigKey}`,
      },
    };
  }

  let giteaToken: WorkspaceGiteaHttpToken | null | undefined = options.giteaToken;
  if (!giteaToken && !options.githubToken && WORKSPACE_NETWORK_GIT_COMMANDS.has(args[0] ?? "")) {
    try {
      giteaToken = await resolveWorkspaceGiteaHttpToken(cwd, args[0] === "push" ? { requireWrite: true } : undefined);
    } catch (err) {
      return {
        ok: false,
        error: {
          code: "INTERNAL",
          message: err instanceof Error ? err.message : String(err),
        },
      };
    }
  }

  const fullArgs = workspaceGitCommandArgs(cwd, args, Boolean(options.githubToken));
  return new Promise((resolve) => {
    const start = Date.now();
    let stdoutBytes = 0;
    let stderrBytes = 0;
    const stdoutChunks: Buffer[] = [];
    const stderrChunks: Buffer[] = [];
    let timedOut = false;
    let outputCapped = false;
    let inputError: Error | undefined;

    let proc: ReturnType<typeof spawn>;
    try {
      
      proc = spawn("/usr/bin/git", fullArgs, {
        cwd,
        stdio: [options.input === undefined ? "ignore" : "pipe", "pipe", "pipe"],
        env: { ...workspaceGitEnvironment(process.env, cwd, options.githubToken, giteaToken),
          ...(options.noEdit ? { GIT_EDITOR: "/usr/bin/true" } : {}),
        },
      });
    } catch (err) {
      resolve({
        ok: false,
        error: { code: "INTERNAL", message: err instanceof Error ? err.message : String(err) },
      });
      return;
    }
    const timer = setTimeout(() => {
      timedOut = true;
      proc.kill("SIGTERM");
    }, timeoutMs);

    proc.stdout?.on("data", (chunk: Buffer) => {
      stdoutBytes += chunk.length;
      if (stdoutBytes > MAX_OUTPUT_BYTES) {
        outputCapped = true;
        proc.kill("SIGTERM");
        return;
      }
      stdoutChunks.push(chunk);
    });
    proc.stderr?.on("data", (chunk: Buffer) => {
      stderrBytes += chunk.length;
      if (stderrBytes < 64 * 1024) stderrChunks.push(chunk);
    });
    proc.on("error", (err) => {
      clearTimeout(timer);
      resolve({
        ok: false,
        error: { code: "INTERNAL", message: err.message },
      });
    });
    proc.on("close", (code) => {
      clearTimeout(timer);
      if (timedOut) {
        resolve({
          ok: false,
          error: { code: "TIMEOUT", cwd, durationMs: Date.now() - start },
        });
        return;
      }
      if (outputCapped) {
        resolve({
          ok: false,
          error: { code: "OUTPUT_TOO_LARGE", cwd, cap: MAX_OUTPUT_BYTES },
        });
        return;
      }
      const stdout = Buffer.concat(stdoutChunks).toString("utf8");
      const stderr = Buffer.concat(stderrChunks).toString("utf8");
      if (code !== 0) {
        if (/not a git repository/i.test(stderr)) {
          resolve({ ok: false, error: { code: "NOT_A_REPO", cwd } });
          return;
        }
        resolve({
          ok: false,
          error: { code: "GIT_FAILED", cwd, status: code ?? -1, stderr: redactGitStderrSecrets(stderr).slice(0, 500) },
        });
        return;
      }
      if (inputError) {
        resolve({ ok: false, error: { code: "INTERNAL", message: inputError.message } });
        return;
      }
      resolve({ ok: true, stdout, stderr });
    });
    if (options.input !== undefined) {
      proc.stdin!.on("error", error => { inputError = error; });
      proc.stdin!.end(options.input);
    }
  });
}

export function parsePorcelain(stdout: string): WorkspaceGitStatusEntry[] {
  if (!stdout) return [];
  const records = stdout.split(NUL).filter((r) => r.length > 0);
  const out: WorkspaceGitStatusEntry[] = [];
  for (let i = 0; i < records.length; i++) {
    const rec = records[i];
    if (rec.length < 3) continue;
    const xy = rec.slice(0, 2);
    const filePath = rec.slice(3);
    const change = porcelainXyToChange(xy);
    if (change === "renamed") {
      i++;
    }
    out.push({ path: filePath, change });
  }
  return out;
}

function porcelainXyToChange(xy: string): WorkspaceGitStatusEntry["change"] {
  if (xy.includes("R") || xy.includes("C")) return "renamed";
  if (xy === "??") return "untracked";
  if (xy.includes("D")) return "deleted";
  if (xy.includes("A")) return "added";
  return "modified";
}

export function parseLog(stdout: string): WorkspaceGitLogEntry[] {
  if (!stdout) return [];
  const records = stdout.split(RECORD_SEPARATOR).map((r) => r.trimStart()).filter(Boolean);
  const out: WorkspaceGitLogEntry[] = [];
  for (const rec of records) {
    const parts = rec.split(UNIT_SEPARATOR);
    if (parts.length < 4) continue;
    const ts = Number.parseInt(parts[2], 10);
    if (!Number.isFinite(ts)) continue;
    out.push({
      sha: parts[0],
      author: parts[1],
      ts,
      subject: parts[3],
    });
  }
  return out;
}

export function parseBranchList(stdout: string): WorkspaceGitBranchEntry[] {
  if (!stdout) return [];
  const out: WorkspaceGitBranchEntry[] = [];
  for (const line of stdout.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const tabIdx = trimmed.indexOf("\t");
    const name = tabIdx >= 0 ? trimmed.slice(0, tabIdx) : trimmed;
    const headFlag = tabIdx >= 0 ? trimmed.slice(tabIdx + 1) : "";
    if (!name) continue;
    out.push({ name, current: headFlag === "*" });
  }
  return out;
}

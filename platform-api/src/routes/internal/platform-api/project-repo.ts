import type { Request, Router, Response } from "express";
import { mountProjectRepositoryAccessRoute } from "./project-repository-access.js";
import { getConnector } from "@octogee/core/connectors";
import { getFreshAccessTokenFromStore as defaultGetFreshAccessToken } from "@octogee/core/connectors/connector-tokens";
import {
  GITEA_URL,
  getToken,
  giteaApi as defaultGiteaApi,
  giteaApiAsUser,
} from "@octogee/core/git-host/gitea-client";
import { projectRepoName, workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import type { FileTarget } from "@octogee/core/workspace/fileTarget";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import { validateFilePath } from "@octogee/shared/types/path-validation";
import { giteaProjectCheckoutRepository, githubCheckpointRepo, projectRepoSourceFromDoc } from "@octogee/shared/types/project";
import {
  addComment as defaultAddComment,
  createIssue as defaultCreateIssue,
  getIssueDetail as defaultGetIssueDetail,
  IssueNotFoundError,
  listIssues as defaultListIssues,
  listLabels as defaultListLabels,
  moveIssue as defaultMoveIssue,
  NotAnIssueError,
  updateIssue as defaultUpdateIssue,
} from "../../../lib/issues.js";
import { GithubProjectError, githubExportProjectIsActive, publishGithubProject } from "../../../lib/github-project-working-copy.js";
import { isValidColumn, isValidLabelName, type ColumnKey } from "../../../lib/issues-write.js";
import {
  asyncRoute,
  ERR_NOT_FOUND,
  hasTransactionSupport,
  isNonEmptyString,
  isNotFoundError,
  isPlainObject,
  isSafeUid,
  isValidGitRef,
  param,
  queryString,
  type PlatformStateApiDeps,
} from "./shared.js";

const MAX_ISSUE_TITLE = 250;
const MAX_ISSUE_BODY = 65_536;
const MAX_COMMENT_BODY = 65_536;
const MAX_ISSUE_LABELS = 20;
const MAX_FILE_WRITE_BYTES = 1_048_576;
const MAX_COMMIT_MESSAGE_LENGTH = 500;
const DEFAULT_COMMITS_LIMIT = 30;
const MAX_COMMITS_LIMIT = 100;
const GIT_SHA_RE = /^[0-9a-fA-F]{4,64}$/u;
const ERR_INVALID_PROJECT_REF = "invalid_project_ref";

function encodePathSegments(filePath: string): string {
  return filePath.split("/").map((segment) => encodeURIComponent(segment)).join("/");
}

function archiveContentType(format: "tar.gz" | "zip" | "bundle"): string {
  if (format === "zip") return "application/zip";
  if (format === "bundle") return "application/octet-stream";
  return "application/gzip";
}

export async function defaultFetchGiteaArchive(
  input: {
    org: string;
    repo: string;
    ref: string;
    format: "tar.gz" | "zip" | "bundle";
  },
  fetchImpl: typeof fetch = fetch,
  baseGiteaUrl: string = GITEA_URL,
  tokenProvider: () => string = getToken,
): Promise<{ status: number; contentType: string; body: Buffer } | null> {
  const baseUrl = new URL(baseGiteaUrl);
  if (
    (baseUrl.protocol !== "http:" && baseUrl.protocol !== "https:")
    || baseUrl.username
    || baseUrl.password
    || baseUrl.search
    || baseUrl.hash
  ) {
    throw new Error("Invalid GITEA_URL configuration");
  }
  const basePath = baseUrl.pathname.endsWith("/") ? baseUrl.pathname.slice(0, -1) : baseUrl.pathname;
  const refPath = encodePathSegments(input.ref);
  baseUrl.pathname = `${basePath}/api/v1/repos/${encodeURIComponent(input.org)}/${encodeURIComponent(input.repo)}/archive/${refPath}.${input.format}`;

  const resp = await fetchImpl(baseUrl.href, {
    method: "GET",
    redirect: "error",
    headers: { Authorization: `token ${tokenProvider()}` },
  });
  if (resp.status === 404) return null;
  if (!resp.ok) {
    throw new Error(`Gitea archive API ${resp.status}`);
  }
  const bytes = Buffer.from(await resp.arrayBuffer());
  return { status: 200, contentType: archiveContentType(input.format), body: bytes };
}

function formatGiteaFileResponse(raw: unknown, requestedPath: string) {
  if (Array.isArray(raw)) {
    return {
      kind: "dir" as const,
      path: requestedPath,
      entries: raw
        .filter(isPlainObject)
        .map((entry) => ({
          name: typeof entry.name === "string" ? entry.name : "",
          path: typeof entry.path === "string" ? entry.path : "",
          type: typeof entry.type === "string" ? entry.type : "file",
          size: typeof entry.size === "number" ? entry.size : 0,
          sha: typeof entry.sha === "string" ? entry.sha : null,
        })),
    };
  }
  if (!isPlainObject(raw)) return null;
  const encoding = typeof raw.encoding === "string" ? raw.encoding : "base64";
  const contentBase64 = typeof raw.content === "string" ? raw.content : "";
  const content = encoding === "base64" ? Buffer.from(contentBase64, "base64").toString("utf8") : undefined;
  return {
    kind: "file" as const,
    path: typeof raw.path === "string" ? raw.path : requestedPath,
    name: typeof raw.name === "string" ? raw.name : "",
    sha: typeof raw.sha === "string" ? raw.sha : null,
    size: typeof raw.size === "number" ? raw.size : 0,
    encoding,
    contentBase64,
    ...(content !== undefined ? { content } : {}),
  };
}

async function resolveProjectIssueTarget(
  deps: PlatformStateApiDeps,
  workspaceSlug: string,
  projectSlug: string,
  actorUidParam: string | undefined,
): Promise<{ ok: true; target: FileTarget } | { ok: false; status: number; error: string }> {
  const { store } = deps;
  const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
  if (!project) return { ok: false, status: 404, error: ERR_NOT_FOUND };

  const repoSource = projectRepoSourceFromDoc(project.repoSource);
  if (repoSource?.provider === "github") {
    const githubDef = getConnector("github");
    if (!githubDef) return { ok: false, status: 503, error: "github_connector_unavailable" };
    if (!hasTransactionSupport(store)) return { ok: false, status: 501, error: "transactions_unsupported" };
    const getFresh = deps.getFreshAccessToken ?? defaultGetFreshAccessToken;
    const token = await getFresh(store, project.ownerUid, githubDef);
    if (!token.ok) {
      return { ok: false, status: 409, error: token.reason };
    }
    return {
      ok: true,
      target: {
        slug: workspaceSlug,
        projectSlug,
        provider: "github",
        org: repoSource.owner,
        repoName: repoSource.repo,
        repository: { kind: "github-checkout" },
        gcsPrefix: `workspaces/${workspaceSlug}/projects/${projectSlug}`,
        githubToken: token.accessToken,
      },
    };
  }

  const actorUid = actorUidParam ?? project.ownerUid;
  const actor = await store.users.records.get(actorUid);
  const sudoUser = actor?.slug ? `ws-${actor.slug}` : `ws-${workspaceSlug}`;
  return {
    ok: true,
    target: {
      slug: workspaceSlug,
      projectSlug,
      provider: "gitea",
      org: workspaceGiteaOrg(workspaceSlug),
      repoName: project.giteaRepoName ?? projectRepoName(projectSlug),
      repository: giteaProjectCheckoutRepository(project.giteaRepoId),
      gcsPrefix: `workspaces/${workspaceSlug}/projects/${projectSlug}`,
      sudoUser,
    },
  };
}

function parseIssueNumber(raw: string): number | null {
  const num = Number(raw);
  return Number.isInteger(num) && num > 0 ? num : null;
}

function parseLabelsInput(raw: unknown): string[] | null | undefined {
  if (raw === undefined) return undefined;
  if (!Array.isArray(raw) || raw.length > MAX_ISSUE_LABELS || raw.some((item) => typeof item !== "string")) {
    return null;
  }
  const labels = raw.map((item) => item.trim()).filter((item) => item.length > 0);
  return labels.every((label) => isValidLabelName(label)) ? labels : null;
}

function parseIssueCreateBody(body: unknown): {
  title: string;
  body: string;
  status: ColumnKey;
  labels?: string[];
} | null {
  if (!isPlainObject(body) || typeof body.title !== "string") return null;
  const title = body.title.trim();
  if (title.length === 0 || title.length > MAX_ISSUE_TITLE) return null;
  if (body.body !== undefined && (typeof body.body !== "string" || body.body.length > MAX_ISSUE_BODY)) {
    return null;
  }
  const statusRaw = body.status ?? "backlog";
  if (typeof statusRaw !== "string" || !isValidColumn(statusRaw)) return null;
  const labels = parseLabelsInput(body.labels);
  if (labels === null) return null;
  return {
    title,
    body: typeof body.body === "string" ? body.body : "",
    status: statusRaw,
    ...(labels ? { labels } : {}),
  };
}

interface IssuePatchInput {
  readonly title?: string;
  readonly body?: string;
  readonly labels?: string[];
  readonly status?: ColumnKey;
}

function parseOptionalBoundedTitle(raw: unknown): string | undefined | null {
  if (raw === undefined) return undefined;
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  return trimmed.length > 0 && trimmed.length <= MAX_ISSUE_TITLE ? trimmed : null;
}

function parseOptionalBoundedBody(raw: unknown): string | undefined | null {
  if (raw === undefined) return undefined;
  return typeof raw === "string" && raw.length <= MAX_ISSUE_BODY ? raw : null;
}

function parseOptionalColumn(raw: unknown): ColumnKey | undefined | null {
  if (raw === undefined) return undefined;
  return typeof raw === "string" && isValidColumn(raw) ? raw : null;
}

function parseIssuePatchBody(body: unknown): IssuePatchInput | null {
  if (!isPlainObject(body)) return null;
  const title = parseOptionalBoundedTitle(body.title);
  const issueBody = parseOptionalBoundedBody(body.body);
  const labels = parseLabelsInput(body.labels);
  const status = parseOptionalColumn(body.status);
  if (title === null || issueBody === null || labels === null || status === null) return null;
  if (title === undefined && issueBody === undefined && labels === undefined && status === undefined) {
    return null;
  }
  return {
    ...(title !== undefined ? { title } : {}),
    ...(issueBody !== undefined ? { body: issueBody } : {}),
    ...(labels !== undefined ? { labels } : {}),
    ...(status !== undefined ? { status } : {}),
  };
}

async function applyIssuePatch(
  issueOps: NonNullable<PlatformStateApiDeps["issues"]>,
  target: FileTarget,
  num: number,
  input: IssuePatchInput,
) {
  let issue;
  if (input.title !== undefined || input.body !== undefined || input.labels !== undefined) {
    issue = await issueOps.updateIssue(target, num, {
      ...(input.title !== undefined ? { title: input.title } : {}),
      ...(input.body !== undefined ? { body: input.body } : {}),
      ...(input.labels !== undefined ? { labels: input.labels } : {}),
    });
  }
  if (input.status !== undefined) {
    issue = await issueOps.moveIssue(target, num, input.status);
  }
  return issue;
}

function respondIssueNotFound(res: Response, error: unknown): boolean {
  if (error instanceof IssueNotFoundError || error instanceof NotAnIssueError) {
    res.status(404).json({ error: ERR_NOT_FOUND });
    return true;
  }
  return false;
}

function readGiteaFile(deps: PlatformStateApiDeps, org: string, endpoint: string): Promise<unknown> {
  const callGiteaApi = deps.giteaApi ?? defaultGiteaApi;
  return callGiteaApi(org, endpoint, "GET");
}

type SudoUserResolution =
  | { ok: true; sudoUser: string }
  | { ok: false; status: number; error: string };

async function resolveGiteaSudoUser(
  store: PlatformStateApiDeps["store"],
  workspaceSlug: string,
  explicitActorUid: string | undefined,
  projectOwnerUid: string,
): Promise<SudoUserResolution> {
  if (explicitActorUid !== undefined) {
    const actor = await store.users.records.get(explicitActorUid);
    if (!actor?.slug || !isValidUsername(actor.slug)) {
      return { ok: false, status: 404, error: "unknown_actor" };
    }
    return { ok: true, sudoUser: `ws-${actor.slug}` };
  }
  const owner = await store.users.records.get(projectOwnerUid);
  const sudoUser = owner?.slug && isValidUsername(owner.slug) ? `ws-${owner.slug}` : `ws-${workspaceSlug}`;
  return { ok: true, sudoUser };
}

export async function defaultWriteGiteaFile(
  input: {
    sudoUser: string;
    org: string;
    repo: string;
    path: string;
    content: string;
    message: string;
    branch?: string;
    sha?: string;
  },
  callAsUser: typeof giteaApiAsUser = giteaApiAsUser,
): Promise<{ path: string; sha: string | null }> {
  const contentsPath = `${input.repo}/contents/${encodePathSegments(input.path)}`;
  const method = input.sha ? "PUT" : "POST";
  const raw = await callAsUser(input.sudoUser, input.org, contentsPath, method, {
    message: input.message,
    content: Buffer.from(input.content, "utf8").toString("base64"),
    ...(input.sha ? { sha: input.sha } : {}),
    ...(input.branch ? { branch: input.branch } : {}),
  });
  const contentObj = isPlainObject(raw) && isPlainObject(raw.content) ? raw.content : null;
  return {
    path: contentObj && typeof contentObj.path === "string" ? contentObj.path : input.path,
    sha: contentObj && typeof contentObj.sha === "string" ? contentObj.sha : null,
  };
}

function giteaErrorStatus(error: unknown): number | null {
  const status = typeof error === "object" && error !== null
    ? (error as { status?: unknown }).status
    : undefined;
  if (typeof status === "number" && Number.isInteger(status)) return status;
  const message = error instanceof Error ? error.message : String(error);
  const match = /^Gitea API (\d{3})\b/u.exec(message);
  return match ? Number(match[1]) : null;
}

function mapGiteaWriteError(error: unknown): { status: number; error: string } | null {
  const status = giteaErrorStatus(error);
  if (status === 403) return { status: 403, error: "forbidden" };
  if (status === 404) return { status: 404, error: ERR_NOT_FOUND };
  if (status === 409) return { status: 409, error: "file_conflict" };
  if (status === 422) return { status: 422, error: "invalid_git_write" };
  return null;
}

interface ProjectFileWriteInput {
  readonly path: string;
  readonly content: string;
  readonly message: string;
  readonly branch?: string;
  readonly sha?: string;
  readonly actorUid?: string;
}

function parseWriteFilePath(raw: unknown): { ok: true; path: string } | { ok: false; error: string } {
  if (typeof raw !== "string") return { ok: false, error: "invalid_file_path" };
  const pathError = validateFilePath(raw);
  if (pathError) return { ok: false, error: pathError };
  const trimmed = raw.trim();
  if (trimmed.endsWith("/") || trimmed.split("/").some((segment) => segment === "." || segment === "..")) {
    return { ok: false, error: "invalid_file_path" };
  }
  return { ok: true, path: trimmed };
}

function parseOptionalWriteOptions(body: Record<string, unknown>):
  | { ok: true; branch?: string; sha?: string; actorUid?: string }
  | { ok: false; error: string } {
  if (body.branch !== undefined && !isValidGitRef(body.branch)) {
    return { ok: false, error: "invalid_branch" };
  }
  if (body.sha !== undefined && (typeof body.sha !== "string" || !GIT_SHA_RE.test(body.sha))) {
    return { ok: false, error: "invalid_sha" };
  }
  if (body.actorUid !== undefined && !isSafeUid(body.actorUid)) {
    return { ok: false, error: "invalid_actor_uid" };
  }
  return {
    ok: true,
    ...(body.branch !== undefined ? { branch: body.branch } : {}),
    ...(body.sha !== undefined ? { sha: body.sha } : {}),
    ...(body.actorUid !== undefined ? { actorUid: body.actorUid } : {}),
  };
}

function parseProjectFileWriteBody(
  body: unknown,
): { ok: true; input: ProjectFileWriteInput } | { ok: false; error: string } {
  if (!isPlainObject(body)) return { ok: false, error: "invalid_file_write_body" };
  const parsedPath = parseWriteFilePath(body.path);
  if (!parsedPath.ok) return parsedPath;
  if (typeof body.content !== "string" || Buffer.byteLength(body.content, "utf8") > MAX_FILE_WRITE_BYTES) {
    return { ok: false, error: "invalid_file_content" };
  }
  if (!isNonEmptyString(body.message) || body.message.length > MAX_COMMIT_MESSAGE_LENGTH) {
    return { ok: false, error: "invalid_commit_message" };
  }
  const opts = parseOptionalWriteOptions(body);
  if (!opts.ok) return opts;
  return {
    ok: true,
    input: {
      path: parsedPath.path,
      content: body.content,
      message: body.message.trim(),
      ...(opts.branch !== undefined ? { branch: opts.branch } : {}),
      ...(opts.sha !== undefined ? { sha: opts.sha } : {}),
      ...(opts.actorUid !== undefined ? { actorUid: opts.actorUid } : {}),
    },
  };
}

function parseCommitsLimit(raw: string | undefined): number | null {
  if (raw === undefined) return DEFAULT_COMMITS_LIMIT;
  if (!/^\d+$/u.test(raw)) return null;
  const parsed = Number(raw);
  return Number.isInteger(parsed) && parsed >= 1 && parsed <= MAX_COMMITS_LIMIT ? parsed : null;
}

function parseCommitsQuery(req: Request):
  | { ok: true; sha?: string; limit: number }
  | { ok: false; error: string } {
  const sha = queryString(req, "sha");
  if (sha !== undefined && !isValidGitRef(sha)) {
    return { ok: false, error: "invalid_sha" };
  }
  const limit = parseCommitsLimit(queryString(req, "limit"));
  if (limit === null) {
    return { ok: false, error: "invalid_limit" };
  }
  return {
    ok: true,
    limit,
    ...(sha !== undefined ? { sha } : {}),
  };
}

function isEmptyRepoError(error: unknown): boolean {
  return giteaErrorStatus(error) === 409;
}

interface NormalizedCommit {
  readonly sha: string;
  readonly treeSha: string | null;
  readonly message: string;
  readonly committedAt: string | null;
  readonly authorName: string | null;
}

function firstNonEmptyString(...values: readonly unknown[]): string | null {
  for (const value of values) {
    if (typeof value === "string" && value.length > 0) return value;
  }
  return null;
}

function plainObjectField(
  obj: Record<string, unknown> | null,
  key: string,
): Record<string, unknown> | null {
  const value = obj?.[key];
  return isPlainObject(value) ? value : null;
}

function normalizeGiteaCommit(entry: Record<string, unknown>): NormalizedCommit {
  const commit = plainObjectField(entry, "commit");
  const tree = plainObjectField(commit, "tree");
  const committer = plainObjectField(commit, "committer");
  const commitAuthor = plainObjectField(commit, "author");
  const userAuthor = plainObjectField(entry, "author");
  return {
    sha: typeof entry.sha === "string" ? entry.sha : "",
    treeSha: firstNonEmptyString(tree?.sha),
    message: typeof commit?.message === "string" ? commit.message : "",
    committedAt: firstNonEmptyString(committer?.date, commitAuthor?.date, entry.created),
    authorName: firstNonEmptyString(commitAuthor?.name, userAuthor?.full_name, userAuthor?.login),
  };
}

function resolveProjectReadRepo(
  project: { readonly repoSource?: unknown; readonly giteaRepoName?: string | null },
  projectSlug: string,
): { readonly repo: string; readonly externalUnsupported: boolean } {
  const repoSource = projectRepoSourceFromDoc(project.repoSource);
  if (repoSource?.provider === "github") {
    const workingCopy = repoSource.workingCopy;
    if (workingCopy?.ready === true && workingCopy.id) {
      return { repo: githubCheckpointRepo(workingCopy.id), externalUnsupported: false };
    }
    return { repo: project.giteaRepoName ?? projectRepoName(projectSlug), externalUnsupported: true };
  }
  return { repo: project.giteaRepoName ?? projectRepoName(projectSlug), externalUnsupported: false };
}

function formatGiteaCommitsResponse(raw: unknown): NormalizedCommit[] | null {
  if (!Array.isArray(raw)) return null;
  return raw.filter(isPlainObject).map(normalizeGiteaCommit);
}

function mountProjectFileRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.get("/workspaces/:slug/projects/:pid/files", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const filePath = queryString(req, "path") ?? "";
    if (filePath) {
      const pathError = validateFilePath(filePath);
      if (pathError) {
        res.status(400).json({ error: pathError });
        return;
      }
    }
    const ref = queryString(req, "ref");
    if (ref !== undefined && !isValidGitRef(ref)) {
      res.status(400).json({ error: "invalid_ref" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const org = workspaceGiteaOrg(workspaceSlug);
    const repo = project.giteaRepoName ?? projectRepoName(projectSlug);
    const refQuery = ref ? `?ref=${encodeURIComponent(ref)}` : "";
    const endpoint = filePath
      ? `${repo}/contents/${encodePathSegments(filePath)}${refQuery}`
      : `${repo}/contents${refQuery}`;

    let raw: unknown;
    try {
      raw = await readGiteaFile(deps, org, endpoint);
    } catch (error) {
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }

    const formatted = formatGiteaFileResponse(raw, filePath);
    if (!formatted) {
      res.status(502).json({ error: "invalid_git_response" });
      return;
    }
    res.json(formatted);
  }));

  router.put("/workspaces/:slug/projects/:pid/files", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const parsed = parseProjectFileWriteBody(req.body);
    if (!parsed.ok) {
      res.status(400).json({ error: parsed.error });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    if (projectRepoSourceFromDoc(project.repoSource)?.provider === "github") {
      res.status(409).json({ error: "external_repo_not_supported" });
      return;
    }
    const org = workspaceGiteaOrg(workspaceSlug);
    const repo = project.giteaRepoName ?? projectRepoName(projectSlug);
    const sudoResolution = await resolveGiteaSudoUser(
      store,
      workspaceSlug,
      parsed.input.actorUid,
      project.ownerUid,
    );
    if (!sudoResolution.ok) {
      res.status(sudoResolution.status).json({ error: sudoResolution.error });
      return;
    }
    const sudoUser = sudoResolution.sudoUser;
    const writeFile = deps.writeGiteaFile ?? defaultWriteGiteaFile;
    let written: { path: string; sha: string | null };
    try {
      written = await writeFile({
        sudoUser,
        org,
        repo,
        path: parsed.input.path,
        content: parsed.input.content,
        message: parsed.input.message,
        ...(parsed.input.branch !== undefined ? { branch: parsed.input.branch } : {}),
        ...(parsed.input.sha !== undefined ? { sha: parsed.input.sha } : {}),
      });
    } catch (error) {
      const mapped = mapGiteaWriteError(error);
      if (mapped) {
        res.status(mapped.status).json({ error: mapped.error });
        return;
      }
      throw error;
    }
    res.status(200).json({ ok: true, path: written.path, sha: written.sha });
  }));

  router.get("/workspaces/:slug/projects/:pid/archive", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const ref = queryString(req, "ref") ?? "main";
    if (!isValidGitRef(ref)) {
      res.status(400).json({ error: "invalid_ref" });
      return;
    }
    const formatRaw = queryString(req, "format") ?? "tar.gz";
    if (formatRaw !== "tar.gz" && formatRaw !== "zip" && formatRaw !== "bundle") {
      res.status(400).json({ error: "invalid_archive_format" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const org = workspaceGiteaOrg(workspaceSlug);
    const resolvedRepo = resolveProjectReadRepo(project, projectSlug);
    if (resolvedRepo.externalUnsupported) {
      res.status(409).json({ error: "external_repo_not_supported" });
      return;
    }
    const fetchArchive = deps.giteaFetchArchive ?? defaultFetchGiteaArchive;
    const archive = await fetchArchive({ org, repo: resolvedRepo.repo, ref, format: formatRaw });
    if (!archive) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.set("Content-Type", archive.contentType);
    res.set("Content-Disposition", `attachment; filename="${projectSlug}.${formatRaw}"`);
    res.set("Cache-Control", "no-store");
    res.status(archive.status).send(archive.body);
  }));
}

function mountProjectCommitRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.get("/workspaces/:slug/projects/:pid/commits", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const parsedQuery = parseCommitsQuery(req);
    if (!parsedQuery.ok) {
      res.status(400).json({ error: parsedQuery.error });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const resolvedRepo = resolveProjectReadRepo(project, projectSlug);
    if (resolvedRepo.externalUnsupported) {
      res.status(409).json({ error: "external_repo_not_supported" });
      return;
    }
    const org = workspaceGiteaOrg(workspaceSlug);
    const repo = resolvedRepo.repo;
    const shaQuery = parsedQuery.sha ? `&sha=${encodeURIComponent(parsedQuery.sha)}` : "";
    const endpoint = `${repo}/commits?limit=${parsedQuery.limit}${shaQuery}`;

    let raw: unknown;
    try {
      raw = await readGiteaFile(deps, org, endpoint);
    } catch (error) {
      if (isEmptyRepoError(error)) {
        res.status(200).json({ commits: [] });
        return;
      }
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }

    const commits = formatGiteaCommitsResponse(raw);
    if (!commits) {
      res.status(502).json({ error: "invalid_git_response" });
      return;
    }
    res.status(200).json({ commits });
  }));
}

function resolveIssueOps(deps: PlatformStateApiDeps): NonNullable<PlatformStateApiDeps["issues"]> {
  return deps.issues ?? {
    listIssues: defaultListIssues,
    listLabels: defaultListLabels,
    getIssueDetail: defaultGetIssueDetail,
    createIssue: defaultCreateIssue,
    updateIssue: defaultUpdateIssue,
    moveIssue: defaultMoveIssue,
    addComment: defaultAddComment,
  };
}

function mountProjectIssueRoutes(router: Router, deps: PlatformStateApiDeps): void {
  router.get("/workspaces/:slug/projects/:pid/issues", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const resolved = await resolveProjectIssueTarget(deps, workspaceSlug, projectSlug, queryString(req, "actorUid"));
    if (!resolved.ok) {
      res.status(resolved.status).json({ error: resolved.error });
      return;
    }
    const issueOps = resolveIssueOps(deps);
    const [issues, labels] = await Promise.all([
      issueOps.listIssues(resolved.target),
      issueOps.listLabels(resolved.target),
    ]);
    res.json({ issues, labels });
  }));

  router.get("/workspaces/:slug/projects/:pid/issues/:number", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    const num = parseIssueNumber(param(req, "number"));
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug) || num === null) {
      res.status(400).json({ error: "invalid_issue_ref" });
      return;
    }
    const resolved = await resolveProjectIssueTarget(deps, workspaceSlug, projectSlug, queryString(req, "actorUid"));
    if (!resolved.ok) {
      res.status(resolved.status).json({ error: resolved.error });
      return;
    }
    try {
      const detail = await resolveIssueOps(deps).getIssueDetail(resolved.target, num);
      res.json(detail);
    } catch (error) {
      if (respondIssueNotFound(res, error)) return;
      throw error;
    }
  }));

  router.post("/workspaces/:slug/projects/:pid/issues", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: ERR_INVALID_PROJECT_REF });
      return;
    }
    const input = parseIssueCreateBody(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_issue_input" });
      return;
    }
    const actorUid = isPlainObject(req.body) && isSafeUid(req.body.actorUid) ? req.body.actorUid : undefined;
    const resolved = await resolveProjectIssueTarget(deps, workspaceSlug, projectSlug, actorUid);
    if (!resolved.ok) {
      res.status(resolved.status).json({ error: resolved.error });
      return;
    }
    const issue = await resolveIssueOps(deps).createIssue(resolved.target, input);
    res.status(201).json({ issue });
  }));

  router.patch("/workspaces/:slug/projects/:pid/issues/:number", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    const num = parseIssueNumber(param(req, "number"));
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug) || num === null) {
      res.status(400).json({ error: "invalid_issue_ref" });
      return;
    }
    const input = parseIssuePatchBody(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_issue_patch" });
      return;
    }
    const actorUid = isPlainObject(req.body) && isSafeUid(req.body.actorUid) ? req.body.actorUid : undefined;
    const resolved = await resolveProjectIssueTarget(deps, workspaceSlug, projectSlug, actorUid);
    if (!resolved.ok) {
      res.status(resolved.status).json({ error: resolved.error });
      return;
    }
    try {
      const issue = await applyIssuePatch(resolveIssueOps(deps), resolved.target, num, input);
      res.json({ issue });
    } catch (error) {
      if (respondIssueNotFound(res, error)) return;
      throw error;
    }
  }));

  router.post("/workspaces/:slug/projects/:pid/issues/:number/comments", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    const num = parseIssueNumber(param(req, "number"));
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug) || num === null) {
      res.status(400).json({ error: "invalid_issue_ref" });
      return;
    }
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.body) || req.body.body.length > MAX_COMMENT_BODY) {
      res.status(400).json({ error: "invalid_comment_body" });
      return;
    }
    const actorUid = isSafeUid(req.body.actorUid) ? req.body.actorUid : undefined;
    const resolved = await resolveProjectIssueTarget(deps, workspaceSlug, projectSlug, actorUid);
    if (!resolved.ok) {
      res.status(resolved.status).json({ error: resolved.error });
      return;
    }
    try {
      const comment = await resolveIssueOps(deps).addComment(resolved.target, num, req.body.body.trim());
      res.status(201).json({ comment });
    } catch (error) {
      if (respondIssueNotFound(res, error)) return;
      throw error;
    }
  }));
}

function parseGithubExportRequest(body: unknown) {
  if (!isPlainObject(body)) return null;
  const { actorUid, commit, checkoutId, baseCommit, repoId } = body;
  const sha = /^[a-f0-9]{40}$/u;
  if (!isSafeUid(actorUid)
    || typeof commit !== "string" || !sha.test(commit) || /^0+$/u.test(commit)
    || typeof baseCommit !== "string" || !sha.test(baseCommit)
    || typeof checkoutId !== "string" || !/^[a-f0-9]{32}$/u.test(checkoutId)
    || typeof repoId !== "number" || !Number.isSafeInteger(repoId) || repoId < 1) return null;
  return { actorUid, commit, checkoutId, baseCommit, repoId };
}

function mountGithubExportRoute(router: Router, deps: PlatformStateApiDeps): void {
  router.post("/workspaces/:slug/projects/:pid/github-export", asyncRoute(async (req, res) => {
    const wid = param(req, "slug");
    const pid = param(req, "pid");
    const input = parseGithubExportRequest(req.body);
    if (!isValidUsername(wid) || !isValidProjectId(pid) || !input) {
      res.status(400).json({ error: "invalid_export_request" });
      return;
    }
    const { actorUid, ...queued } = input;
    const project = await deps.store.workspaces.projects.get(wid, pid);
    if (project?.ownerUid !== actorUid || !githubExportProjectIsActive(project)) {
      res.status(403).json({ error: "project_owner_required" });
      return;
    }
    const source = projectRepoSourceFromDoc(project.repoSource);
    if (!source?.workingCopy?.ready) {
      res.status(409).json({ error: "waiting_for_upstream" });
      return;
    }
    try {
      const result = await publishGithubProject({ wid, pid, uid: actorUid }, source, `Update ${pid}`, queued);
      res.json(result);
    } catch (error) {
      if (!(error instanceof GithubProjectError)) throw error;
      res.status(error.status).json({ error: error.code });
    }
  }));
}

export function mountPlatformProjectRepoRoutes(router: Router, deps: PlatformStateApiDeps): void {
  mountProjectFileRoutes(router, deps);
  mountProjectCommitRoutes(router, deps);
  mountGithubExportRoute(router, deps);
  mountProjectRepositoryAccessRoute(router, deps);
  mountProjectIssueRoutes(router, deps);
}

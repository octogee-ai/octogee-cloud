import type { Router, Response } from "express";
import { getConnector } from "@octogee/core/connectors";
import { getFreshAccessTokenFromStore as defaultGetFreshAccessToken } from "@octogee/core/connectors/connector-tokens";
import {
  GITEA_URL,
  getToken,
  giteaApi as defaultGiteaApi,
} from "@octogee/core/git-host/gitea-client";
import { projectRepoName, workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import type { FileTarget } from "@octogee/core/workspace/fileTarget";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import { validateFilePath } from "@octogee/shared/types/path-validation";
import { projectRepoSourceFromDoc } from "@octogee/shared/types/project";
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

function encodePathSegments(filePath: string): string {
  return filePath.split("/").map((segment) => encodeURIComponent(segment)).join("/");
}

async function defaultFetchGiteaArchive(input: {
  org: string;
  repo: string;
  ref: string;
  format: "tar.gz" | "zip";
}): Promise<{ status: number; contentType: string; body: Buffer } | null> {
  const baseUrl = new URL(GITEA_URL);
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

  const resp = await fetch(baseUrl.href, {
    method: "GET",
    redirect: "error",
    headers: { Authorization: `token ${getToken()}` },
  });
  if (resp.status === 404) return null;
  if (!resp.ok) {
    throw new Error(`Gitea archive API ${resp.status}`);
  }
  const bytes = Buffer.from(await resp.arrayBuffer());
  const contentType = input.format === "zip" ? "application/zip" : "application/gzip";
  return { status: 200, contentType, body: bytes };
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

function mountProjectFileRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const { store } = deps;

  router.get("/workspaces/:slug/projects/:pid/files", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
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

  router.get("/workspaces/:slug/projects/:pid/archive", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const projectSlug = param(req, "pid");
    if (!isValidUsername(workspaceSlug) || !isValidProjectId(projectSlug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const ref = queryString(req, "ref") ?? "main";
    if (!isValidGitRef(ref)) {
      res.status(400).json({ error: "invalid_ref" });
      return;
    }
    const formatRaw = queryString(req, "format") ?? "tar.gz";
    if (formatRaw !== "tar.gz" && formatRaw !== "zip") {
      res.status(400).json({ error: "invalid_archive_format" });
      return;
    }
    const project = await store.workspaces.projects.get(workspaceSlug, projectSlug);
    if (!project) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const org = workspaceGiteaOrg(workspaceSlug);
    const repo = project.giteaRepoName ?? projectRepoName(projectSlug);
    const fetchArchive = deps.giteaFetchArchive ?? defaultFetchGiteaArchive;
    const archive = await fetchArchive({ org, repo, ref, format: formatRaw });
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
      res.status(400).json({ error: "invalid_project_ref" });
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
      res.status(400).json({ error: "invalid_project_ref" });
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

export function mountPlatformProjectRepoRoutes(router: Router, deps: PlatformStateApiDeps): void {
  mountProjectFileRoutes(router, deps);
  mountProjectIssueRoutes(router, deps);
}

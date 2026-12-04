import { isDeepStrictEqual } from "node:util";
import type { Router } from "express";
import { GITEA_URL, getToken, giteaApiAsUser } from "@octogee/core/git-host/gitea-client";
import { giteaUsername, projectRepoName, workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import { isValidProjectId, isValidUsername } from "@octogee/shared/types/identity";
import { githubCheckpointRepo, projectRepoSourceFromDoc } from "@octogee/shared/types/project";
import { githubExportProjectIsActive } from "../../../lib/github-project-working-copy.js";
import {
  asyncRoute,
  ERR_NOT_FOUND,
  isNotFoundError,
  isPlainObject,
  isSafeUid,
  param,
  type PlatformStateApiDeps,
} from "./shared.js";

function isNativeId(id: unknown): id is number {
  return typeof id === "number" && Number.isSafeInteger(id) && id > 0;
}

async function readBinding(store: PlatformStateApiDeps["store"], workspace: string, slug: string) {
  const project = await store.workspaces.projects.get(workspace, slug);
  if (!project || !githubExportProjectIsActive(project) || !isSafeUid(project.ownerUid)) return null;
  const source = projectRepoSourceFromDoc(project.repoSource);
  const copy = source?.workingCopy;
  if (project.repoSource !== null && (!copy || !copy.ready)) return null;

  const repositoryId = copy ? copy.repositoryId : project.giteaRepoId;
  if (!isNativeId(repositoryId)) return null;
  const owner = await store.users.records.get(project.ownerUid);
  if (!owner?.slug || !isValidUsername(owner.slug)) return null;

  return {
    ownerUid: project.ownerUid,
    accountLogin: giteaUsername(owner.slug),
    repositoryId,
    repoOwner: workspaceGiteaOrg(workspace),
    repoName: copy ? githubCheckpointRepo(copy.id) : project.giteaRepoName ?? projectRepoName(slug),
    repoSource: project.repoSource,
    updatedAt: project.updatedAt,
  };
}

async function readNativeAccount(login: string): Promise<number | null> {
  const url = new URL(GITEA_URL);
  if ((url.protocol !== "http:" && url.protocol !== "https:") || url.username || url.password || url.search || url.hash) {
    throw new Error("Invalid GITEA_URL configuration");
  }
  url.pathname = `${url.pathname.replace(/\/$/u, "")}/api/v1/user`;
  const response = await fetch(url, {
    method: "GET",
    redirect: "error",
    signal: AbortSignal.timeout(5_000),
    headers: { Authorization: `token ${getToken()}`, Accept: "application/json", Sudo: login },
  });
  if (response.status === 403 || response.status === 404) return null;
  if (!response.ok) throw new Error(`Gitea account lookup failed (${response.status})`);
  const account: unknown = await response.json();
  return isPlainObject(account) && account.login === login && isNativeId(account.id) ? account.id : null;
}

async function readRepositoryAccess(login: string, owner: string, name: string, id: number): Promise<boolean | null> {
  let repo: unknown;
  try {
    repo = await giteaApiAsUser(login, owner, name);
  } catch (error) {
    if (isNotFoundError(error) || (error instanceof Error && error.message === "Gitea API 403")) return null;
    throw error;
  }
  if (!isPlainObject(repo) || repo.id !== id || repo.name !== name ||
    !isPlainObject(repo.owner) || repo.owner.login !== owner) return null;
  return isPlainObject(repo.permissions) && repo.permissions.push === true;
}

export function mountProjectRepositoryAccessRoute(router: Router, { store }: PlatformStateApiDeps): void {
  router.get("/workspaces/:slug/projects/:pid/repository-access", asyncRoute(async (req, res) => {
    const workspace = param(req, "slug");
    const slug = param(req, "pid");
    if (!isValidUsername(workspace) || !isValidProjectId(slug)) {
      res.status(400).json({ error: "invalid_project_ref" });
      return;
    }
    const binding = await readBinding(store, workspace, slug);
    if (!binding) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    const { ownerUid, accountLogin, repositoryId, repoOwner, repoName } = binding;
    const accountId = await readNativeAccount(accountLogin);
    const canWrite = accountId === null ? null : await readRepositoryAccess(accountLogin, repoOwner, repoName, repositoryId);
    if (accountId === null || canWrite === null || !isDeepStrictEqual(binding, await readBinding(store, workspace, slug))) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.set("Cache-Control", "no-store").json({ ownerUid, accountId, accountLogin, repositoryId, repoOwner, repoName, canWrite });
  }));
}

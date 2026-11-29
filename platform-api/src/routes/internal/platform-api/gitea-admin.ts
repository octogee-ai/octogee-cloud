import type { Router } from "express";
import { giteaApi as defaultGiteaApi } from "@octogee/core/git-host/gitea-client";
import { isValidUsername } from "@octogee/shared/types/identity";
import {
  asyncRoute,
  GITEA_REPO_RE,
  GITEA_USERNAME_RE,
  isNotFoundError,
  isPlainObject,
  param,
  type PlatformStateApiDeps,
} from "./shared.js";

const VALID_COLLABORATOR_PERMISSIONS: ReadonlySet<string> = new Set(["read", "write", "admin"]);

function isValidRepoSegment(value: string): boolean {
  return GITEA_REPO_RE.test(value) && value !== "." && value !== ".." && !value.includes("..");
}

function isValidGiteaUsername(value: string): boolean {
  return GITEA_USERNAME_RE.test(value) && value !== "." && value !== ".." && !value.includes("..");
}

export function mountPlatformGiteaAdminRoutes(router: Router, deps: PlatformStateApiDeps): void {
  router.put("/gitea/:org/:repo/collaborators/:username", asyncRoute(async (req, res) => {
    const org = param(req, "org");
    const repo = param(req, "repo");
    const username = param(req, "username");
    if (!isValidUsername(org) || !isValidRepoSegment(repo) || !isValidGiteaUsername(username)) {
      res.status(400).json({ error: "invalid_gitea_collaborator_ref" });
      return;
    }
    const rawPermission = isPlainObject(req.body) && req.body.permission !== undefined
      ? req.body.permission
      : "read";
    if (typeof rawPermission !== "string" || !VALID_COLLABORATOR_PERMISSIONS.has(rawPermission)) {
      res.status(400).json({ error: "invalid_collaborator_permission" });
      return;
    }
    const callGiteaApi = deps.giteaApi ?? defaultGiteaApi;
    await callGiteaApi(org, `${repo}/collaborators/${username}`, "PUT", { permission: rawPermission });
    res.json({ ok: true, org, repo, username, permission: rawPermission });
  }));

  router.delete("/gitea/:org/:repo/collaborators/:username", asyncRoute(async (req, res) => {
    const org = param(req, "org");
    const repo = param(req, "repo");
    const username = param(req, "username");
    if (!isValidUsername(org) || !isValidRepoSegment(repo) || !isValidGiteaUsername(username)) {
      res.status(400).json({ error: "invalid_gitea_collaborator_ref" });
      return;
    }
    const callGiteaApi = deps.giteaApi ?? defaultGiteaApi;
    try {
      await callGiteaApi(org, `${repo}/collaborators/${username}`, "DELETE");
    } catch (error) {
      if (!isNotFoundError(error)) throw error;
    }
    res.status(204).end();
  }));
}

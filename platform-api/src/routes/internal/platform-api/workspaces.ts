import type { Router } from "express";
import type { PlatformStateRepositories, WorkspaceMemberRole } from "@octogee/core/platform-state";
import {
  asyncRoute,
  ERR_NOT_FOUND,
  isNonEmptyString,
  isNullableBoolean,
  isNullableString,
  isPlainObject,
  param,
  parseMemberJoinedAt,
  queryString,
} from "./shared.js";

const VALID_WORKSPACE_INCLUDES: ReadonlySet<string> = new Set([
  "channels",
  "members",
  "projects",
  "agentIdentity",
]);

function parseWorkspaceIncludes(raw: string | undefined): { ok: true; includes: Set<string> } | { ok: false; invalid: string } {
  const includes = new Set<string>();
  if (!raw) return { ok: true, includes };
  for (const token of raw.split(",")) {
    const name = token.trim();
    if (!name) continue;
    if (!VALID_WORKSPACE_INCLUDES.has(name)) {
      return { ok: false, invalid: name };
    }
    includes.add(name);
  }
  return { ok: true, includes };
}

export function mountPlatformWorkspaceRoutes(router: Router, store: PlatformStateRepositories): void {
  router.post("/workspaces", asyncRoute(async (req, res) => {
    if (!isPlainObject(req.body) || !isNonEmptyString(req.body.slug) || !isNonEmptyString(req.body.ownerUid)) {
      res.status(400).json({ error: "invalid_workspace_input" });
      return;
    }
    const slug = req.body.slug.trim();
    const ownerUid = req.body.ownerUid.trim();
    await store.workspaces.records.put({
      slug,
      id: typeof req.body.id === "string" && req.body.id.trim().length > 0 ? req.body.id.trim() : slug,
      ownerUid,
      ownerActive: isNullableBoolean(req.body.ownerActive) ? req.body.ownerActive : true,
      mattermostTeamId: isNullableString(req.body.mattermostTeamId) ? req.body.mattermostTeamId : null,
      giteaOrgName: isNullableString(req.body.giteaOrgName) ? req.body.giteaOrgName : null,
      giteaRepoName: isNullableString(req.body.giteaRepoName) ? req.body.giteaRepoName : null,
      createdAt: { serverNow: true },
      updatedAt: { serverNow: true },
    });
    const workspace = await store.workspaces.records.get(slug);
    res.status(201).json(workspace);
  }));

  router.delete("/workspaces/:slug", asyncRoute(async (req, res) => {
    await store.workspaces.records.delete(param(req, "slug"));
    res.status(204).end();
  }));

  router.get("/workspaces/:slug", asyncRoute(async (req, res) => {
    const slug = param(req, "slug");
    const parsedIncludes = parseWorkspaceIncludes(queryString(req, "include"));
    if (!parsedIncludes.ok) {
      res.status(400).json({ error: "invalid_include", include: parsedIncludes.invalid });
      return;
    }
    const { includes } = parsedIncludes;
    const workspace = await store.workspaces.records.get(slug);
    if (!workspace) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    if (includes.size === 0) {
      res.json(workspace);
      return;
    }
    const [channels, members, projects, agentIdentity] = await Promise.all([
      includes.has("channels")
        ? store.workspaces.channels.list({ workspaceSlug: slug, projectSlug: null })
        : undefined,
      includes.has("members") ? store.workspaces.members.list(slug) : undefined,
      includes.has("projects") ? store.workspaces.projects.list(slug) : undefined,
      includes.has("agentIdentity") ? store.workspaces.agentIdentities.get(workspace.ownerUid) : undefined,
    ]);
    res.json({
      ...workspace,
      ...(includes.has("channels") ? { channels } : {}),
      ...(includes.has("members") ? { members } : {}),
      ...(includes.has("projects") ? { projects } : {}),
      ...(includes.has("agentIdentity") ? { agentIdentity } : {}),
    });
  }));

  router.get("/workspaces/:slug/members", asyncRoute(async (req, res) => {
    const items = await store.workspaces.members.list(param(req, "slug"));
    res.json({ items });
  }));

  router.get("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    const member = await store.workspaces.members.get(param(req, "slug"), param(req, "uid"));
    if (!member) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(member);
  }));

  router.put("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    const workspaceSlug = param(req, "slug");
    const uid = param(req, "uid");
    if (!isPlainObject(req.body) || (req.body.role !== "owner" && req.body.role !== "member")) {
      res.status(400).json({ error: "invalid_member_input" });
      return;
    }
    const role: WorkspaceMemberRole = req.body.role;
    const joinedAt = parseMemberJoinedAt(req.body.joinedAt);
    if (joinedAt === undefined) {
      res.status(400).json({ error: "invalid_joined_at" });
      return;
    }
    const mattermostUserId = req.body.mattermostUserId ?? null;
    if (!isNullableString(mattermostUserId)) {
      res.status(400).json({ error: "invalid_mattermost_user_id" });
      return;
    }
    await store.workspaces.members.put({
      workspaceSlug,
      uid,
      role,
      joinedAt,
      mattermostUserId,
      ...(isNullableString(req.body.mattermostChannelId) ? { mattermostChannelId: req.body.mattermostChannelId } : {}),
      ...(isNullableString(req.body.canonicalSource) ? { canonicalSource: req.body.canonicalSource } : {}),
      ...(isNullableString(req.body.canonicalState) ? { canonicalState: req.body.canonicalState } : {}),
    });
    const member = await store.workspaces.members.get(workspaceSlug, uid);
    res.json(member);
  }));

  router.delete("/workspaces/:slug/members/:uid", asyncRoute(async (req, res) => {
    await store.workspaces.members.delete(param(req, "slug"), param(req, "uid"));
    res.status(204).end();
  }));

  router.get("/workspaces/:slug/channels", asyncRoute(async (req, res) => {
    const projectSlug = queryString(req, "projectSlug") ?? null;
    const items = await store.workspaces.channels.list({
      workspaceSlug: param(req, "slug"),
      projectSlug,
    });
    res.json({ items });
  }));

  router.get("/workspaces/:slug/channels/:channelId", asyncRoute(async (req, res) => {
    const projectSlug = queryString(req, "projectSlug") ?? null;
    const channel = await store.workspaces.channels.get(
      { workspaceSlug: param(req, "slug"), projectSlug },
      param(req, "channelId"),
    );
    if (!channel) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(channel);
  }));

  router.get("/channels/by-mattermost/:mmChannelId", asyncRoute(async (req, res) => {
    const channel = await store.workspaces.channels.findByMattermostChannelId(param(req, "mmChannelId"));
    if (!channel) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    res.json(channel);
  }));
}

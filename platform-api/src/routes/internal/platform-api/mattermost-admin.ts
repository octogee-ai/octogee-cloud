import type { Router, Response } from "express";
import { mountMattermostEnsureRoutes } from "./mattermost-ensure.js";
import { projectAgentSecretDocId } from "@octogee/core/mattermost/project-agent";
import { isValidProjectId } from "@octogee/shared/types/identity";
import {
  mmApi as defaultMmApi,
  mmUploadAvatarBuffer as defaultMmUploadAvatar,
} from "../../../lib/mattermost.js";
import {
  asyncRoute,
  decodeBase64Payload,
  ERR_NOT_FOUND,
  isNonEmptyString,
  isNotFoundError,
  isPlainObject,
  isSafeUid,
  isValidMmId,
  MAX_AVATAR_BYTES,
  MM_CHANNEL_NAME_RE,
  MM_USERNAME_RE,
  param,
  queryString,
  type PlatformStateApiDeps,
} from "./shared.js";

const MAX_POST_MESSAGE = 16_384;
const MAX_LOOKUP_BATCH = 200;
const MAX_TEAM_DISPLAY_NAME = 64;

function isConflictError(error: unknown): boolean {
  const status = typeof error === "object" && error !== null
    ? (error as { status?: unknown }).status
    : undefined;
  if (status === 409) return true;
  const message = error instanceof Error ? error.message : String(error);
  return message.includes("user_already_in_channel");
}

function parseBoundedInt(raw: string | undefined, fallback: number, min: number, max: number): number | null {
  if (raw === undefined) return fallback;
  if (!/^\d+$/u.test(raw)) return null;
  const parsed = Number(raw);
  if (!Number.isInteger(parsed) || parsed < min || parsed > max) return null;
  return parsed;
}

function extractMmUserId(body: unknown): string | null {
  if (!isPlainObject(body)) return null;
  const candidate = body.mmUserId ?? body.userId;
  return isValidMmId(candidate) ? candidate : null;
}

function invalidPostOption({ rootId, pendingPostId, props }: Record<string, unknown>): string | undefined {
  if (rootId !== undefined && rootId !== "" && !isValidMmId(rootId)) return "invalid_root_id";
  if (pendingPostId !== undefined && (typeof pendingPostId !== "string" || !/^[A-Za-z0-9._:-]{1,128}$/u.test(pendingPostId))) {
    return "invalid_pending_post_id";
  }
  if (props !== undefined && !isPlainObject(props)) return "invalid_post_props";
  return undefined;
}

async function resolvePostToken(
  deps: PlatformStateApiDeps,
  body: Record<string, unknown>,
): Promise<{ ok: true; token: string | undefined } | { ok: false; status: number; error: string }> {
  const asRole = body.as ?? "admin";
  if (asRole === "admin") return { ok: true, token: undefined };
  if (asRole === "coach") {
    if (!isSafeUid(body.uid)) return { ok: false, status: 400, error: "invalid_uid" };
    const secret = await deps.store.secrets.get(body.uid, "coachMattermost");
    if (secret?.kind !== "coach-mattermost" || !secret.personalToken) {
      return { ok: false, status: 404, error: "coach_credentials_not_found" };
    }
    return { ok: true, token: secret.personalToken };
  }
  if (asRole === "project-agent") {
    if (!isSafeUid(body.uid) || !isValidProjectId(body.projectSlug)) {
      return { ok: false, status: 400, error: "invalid_project_agent_sender" };
    }
    const secret = await deps.store.secrets.get(body.uid, projectAgentSecretDocId(body.projectSlug));
    if (secret?.kind !== "project-agent-mattermost" || !secret.personalToken) {
      return { ok: false, status: 404, error: "project_agent_credentials_not_found" };
    }
    return { ok: true, token: secret.personalToken };
  }
  return { ok: false, status: 400, error: "invalid_post_sender" };
}

type LookupHandler = (
  callMmApi: typeof defaultMmApi,
  body: Record<string, unknown>,
  res: Response,
) => Promise<void>;

const LOOKUP_HANDLERS: Readonly<Record<string, LookupHandler>> = {
  channel: async (callMmApi, body, res) => {
    if (!isValidMmId(body.channelId)) {
      res.status(400).json({ error: "invalid_channel_id" });
      return;
    }
    const channel = await callMmApi(`/channels/${encodeURIComponent(body.channelId)}`);
    res.json({ channel });
  },
  "channel-by-name": async (callMmApi, body, res) => {
    if (!isValidMmId(body.teamId) || typeof body.channelName !== "string" || !MM_CHANNEL_NAME_RE.test(body.channelName)) {
      res.status(400).json({ error: "invalid_channel_lookup" });
      return;
    }
    const channel = await callMmApi(
      `/teams/${encodeURIComponent(body.teamId)}/channels/name/${encodeURIComponent(body.channelName)}`,
    );
    res.json({ channel });
  },
  user: async (callMmApi, body, res) => {
    if (!isValidMmId(body.userId)) {
      res.status(400).json({ error: "invalid_user_id" });
      return;
    }
    const user = await callMmApi(`/users/${encodeURIComponent(body.userId)}`);
    res.json({ user });
  },
  "user-by-username": async (callMmApi, body, res) => {
    if (typeof body.username !== "string" || !MM_USERNAME_RE.test(body.username)) {
      res.status(400).json({ error: "invalid_username" });
      return;
    }
    const user = await callMmApi(`/users/username/${encodeURIComponent(body.username)}`);
    res.json({ user });
  },
  "users-by-ids": async (callMmApi, body, res) => {
    const ids = body.userIds;
    if (!Array.isArray(ids) || ids.length > MAX_LOOKUP_BATCH || !ids.every(isValidMmId)) {
      res.status(400).json({ error: "invalid_user_ids" });
      return;
    }
    if (ids.length === 0) {
      res.json({ users: [] });
      return;
    }
    const users = await callMmApi("/users/ids", "POST", ids);
    res.json({ users: Array.isArray(users) ? users : [] });
  },
  "users-by-usernames": async (callMmApi, body, res) => {
    const usernames = body.usernames;
    const valid = Array.isArray(usernames)
      && usernames.length <= MAX_LOOKUP_BATCH
      && usernames.every((name): name is string => typeof name === "string" && MM_USERNAME_RE.test(name));
    if (!valid) {
      res.status(400).json({ error: "invalid_usernames" });
      return;
    }
    if (usernames.length === 0) {
      res.json({ users: [] });
      return;
    }
    const users = await callMmApi("/users/usernames", "POST", usernames);
    res.json({ users: Array.isArray(users) ? users : [] });
  },
};

async function handleMattermostLookup(
  callMmApi: typeof defaultMmApi,
  body: Record<string, unknown>,
  res: Response,
): Promise<void> {
  const kind = typeof body.kind === "string" ? body.kind : "";
  const handler = Object.prototype.hasOwnProperty.call(LOOKUP_HANDLERS, kind)
    ? LOOKUP_HANDLERS[kind]
    : undefined;
  if (!handler) {
    res.status(400).json({ error: "invalid_lookup_kind" });
    return;
  }
  try {
    await handler(callMmApi, body, res);
  } catch (error) {
    if (isNotFoundError(error)) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    throw error;
  }
}

interface NormalizedChannelPost {
  readonly id: string;
  readonly user_id: string;
  readonly create_at: number;
  readonly delete_at: number;
  readonly type: string;
}

function normalizeChannelPost(key: string, entry: unknown): NormalizedChannelPost | null {
  if (!isPlainObject(entry)) return null;
  if (entry.id !== undefined && typeof entry.id !== "string") return null;
  if (typeof entry.user_id !== "string" || typeof entry.type !== "string") return null;
  if (typeof entry.create_at !== "number" || !Number.isFinite(entry.create_at)) return null;
  if (typeof entry.delete_at !== "number" || !Number.isFinite(entry.delete_at)) return null;
  return {
    id: entry.id ?? key,
    user_id: entry.user_id,
    create_at: entry.create_at,
    delete_at: entry.delete_at,
    type: entry.type,
  };
}

function normalizeChannelPostsResponse(raw: unknown): {
  order: string[];
  posts: Record<string, NormalizedChannelPost>;
} | null {
  if (!isPlainObject(raw) || !Array.isArray(raw.order) || !isPlainObject(raw.posts)) return null;
  const order: string[] = [];
  for (const id of raw.order) {
    if (typeof id !== "string" || id.length === 0) return null;
    order.push(id);
  }
  const posts: Record<string, NormalizedChannelPost> = {};
  for (const [key, entry] of Object.entries(raw.posts)) {
    const normalized = normalizeChannelPost(key, entry);
    if (!normalized) return null;
    posts[key] = normalized;
  }
  if (order.some((id) => !Object.hasOwn(posts, id))) return null;
  return { order, posts };
}

async function handleGetChannelPosts(
  callMm: NonNullable<PlatformStateApiDeps["mmApi"]>,
  channelId: string,
  before: string | undefined,
  perPage: number,
  res: Response,
): Promise<void> {
  const beforeQuery = before ? `&before=${encodeURIComponent(before)}` : "";
  let raw: unknown;
  try {
    raw = await callMm(`/channels/${encodeURIComponent(channelId)}/posts?per_page=${perPage}${beforeQuery}`);
  } catch (error) {
    if (isNotFoundError(error)) {
      res.status(404).json({ error: ERR_NOT_FOUND });
      return;
    }
    throw error;
  }
  const normalized = normalizeChannelPostsResponse(raw);
  if (!normalized) {
    res.status(502).json({ error: "invalid_mattermost_response" });
    return;
  }
  res.json(normalized);
}

function mountMattermostTeamRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const mm = () => deps.mmApi ?? defaultMmApi;

  router.patch("/mattermost/teams/:teamId", asyncRoute(async (req, res) => {
    const teamId = param(req, "teamId");
    const body = isPlainObject(req.body) ? req.body : {};
    const displayName = typeof body.displayName === "string" ? body.displayName.trim() : "";
    if (!isValidMmId(teamId) || displayName.length === 0 || displayName.length > MAX_TEAM_DISPLAY_NAME) {
      res.status(400).json({ error: "invalid_team_patch_input" });
      return;
    }
    try {
      await mm()(`/teams/${encodeURIComponent(teamId)}/patch`, "PUT", {
        display_name: displayName,
      });
      res.json({ ok: true, teamId, displayName });
    } catch (error) {
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }
  }));

  router.post("/mattermost/teams/:teamId/members", asyncRoute(async (req, res) => {
    const teamId = param(req, "teamId");
    const mmUserId = extractMmUserId(req.body);
    if (!isValidMmId(teamId) || !mmUserId) {
      res.status(400).json({ error: "invalid_team_member_input" });
      return;
    }
    try {
      const result = await mm()(`/teams/${encodeURIComponent(teamId)}/members`, "POST", {
        team_id: teamId,
        user_id: mmUserId,
      });
      res.json({ ok: true, teamId, mmUserId, member: result });
    } catch (error) {
      if (isConflictError(error)) {
        res.json({ ok: true, teamId, mmUserId, alreadyMember: true });
        return;
      }
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }
  }));
}

export function mountPlatformMattermostAdminRoutes(router: Router, deps: PlatformStateApiDeps): void {
  const mm = () => deps.mmApi ?? defaultMmApi;
  const uploadAvatar = () => deps.mmUploadAvatarBuffer ?? defaultMmUploadAvatar;

  router.get("/mattermost/channels/:channelId/members", asyncRoute(async (req, res) => {
    const channelId = param(req, "channelId");
    if (!isValidMmId(channelId)) {
      res.status(400).json({ error: "invalid_channel_id" });
      return;
    }
    const page = parseBoundedInt(queryString(req, "page"), 0, 0, 10_000);
    const perPage = parseBoundedInt(queryString(req, "perPage"), 200, 1, 200);
    if (page === null || perPage === null) {
      res.status(400).json({ error: "invalid_pagination" });
      return;
    }
    try {
      const members = await mm()(
        `/channels/${encodeURIComponent(channelId)}/members?page=${page}&per_page=${perPage}`,
      );
      res.json({ items: Array.isArray(members) ? members : [] });
    } catch (error) {
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }
  }));

  router.post("/mattermost/channels/:channelId/members", asyncRoute(async (req, res) => {
    const channelId = param(req, "channelId");
    const mmUserId = extractMmUserId(req.body);
    if (!isValidMmId(channelId) || !mmUserId) {
      res.status(400).json({ error: "invalid_channel_member_input" });
      return;
    }
    try {
      const result = await mm()(`/channels/${encodeURIComponent(channelId)}/members`, "POST", {
        user_id: mmUserId,
      });
      res.json({ ok: true, channelId, mmUserId, member: result });
    } catch (error) {
      if (isConflictError(error)) {
        res.json({ ok: true, channelId, mmUserId, alreadyMember: true });
        return;
      }
      if (isNotFoundError(error)) {
        res.status(404).json({ error: ERR_NOT_FOUND });
        return;
      }
      throw error;
    }
  }));

  const handleRemoveChannelMember = asyncRoute(async (req, res) => {
    const channelId = param(req, "channelId");
    const mmUserId = param(req, "mmUserId")
      || queryString(req, "mmUserId")
      || queryString(req, "userId")
      || extractMmUserId(req.body)
      || "";
    if (!isValidMmId(channelId) || !isValidMmId(mmUserId)) {
      res.status(400).json({ error: "invalid_channel_member_input" });
      return;
    }
    try {
      await mm()(
        `/channels/${encodeURIComponent(channelId)}/members/${encodeURIComponent(mmUserId)}`,
        "DELETE",
      );
    } catch (error) {
      if (!isNotFoundError(error)) throw error;
    }
    res.status(204).end();
  });

  router.delete("/mattermost/channels/:channelId/members/:mmUserId", handleRemoveChannelMember);
  router.delete("/mattermost/channels/:channelId/members", handleRemoveChannelMember);

  mountMattermostEnsureRoutes(router, deps);
  mountMattermostTeamRoutes(router, deps);

  router.get("/mattermost/channels/:channelId/posts", asyncRoute(async (req, res) => {
    const channelId = param(req, "channelId");
    if (!isValidMmId(channelId)) {
      res.status(400).json({ error: "invalid_channel_id" });
      return;
    }
    const perPage = parseBoundedInt(queryString(req, "perPage"), 100, 1, 200);
    if (perPage === null) {
      res.status(400).json({ error: "invalid_pagination" });
      return;
    }
    const before = queryString(req, "before");
    if (before !== undefined && !isValidMmId(before)) {
      res.status(400).json({ error: "invalid_before_post_id" });
      return;
    }
    await handleGetChannelPosts(mm(), channelId, before, perPage, res);
  }));

  router.post("/mattermost/posts", asyncRoute(async (req, res) => {
    if (!isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_post_input" });
      return;
    }
    const { channelId, message, rootId, props, pendingPostId } = req.body;
    if (!isValidMmId(channelId) || !isNonEmptyString(message) || message.length > MAX_POST_MESSAGE) {
      res.status(400).json({ error: "invalid_post_input" });
      return;
    }
    const error = invalidPostOption(req.body);
    if (error) {
      res.status(400).json({ error });
      return;
    }
    const sender = await resolvePostToken(deps, req.body);
    if (!sender.ok) {
      res.status(sender.status).json({ error: sender.error });
      return;
    }
    const created = await mm()(
      "/posts",
      "POST",
      {
        channel_id: channelId,
        message,
        ...(isValidMmId(rootId) ? { root_id: rootId } : {}),
        ...(props ? { props } : {}),
        ...(pendingPostId !== undefined ? { pending_post_id: pendingPostId } : {}),
      },
      sender.token,
    );
    res.status(201).json(created);
  }));

  router.post("/mattermost/users/:mmUserId/avatar", asyncRoute(async (req, res) => {
    const mmUserId = param(req, "mmUserId");
    if (!isValidMmId(mmUserId) || !isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_avatar_input" });
      return;
    }
    const rawBase64 = req.body.imageBase64 ?? req.body.avatarBase64 ?? req.body.pngBase64;
    const buffer = decodeBase64Payload(rawBase64, MAX_AVATAR_BYTES);
    if (!buffer) {
      res.status(400).json({ error: "invalid_avatar_payload" });
      return;
    }
    const ok = await uploadAvatar()(mmUserId, buffer);
    if (!ok) {
      res.status(502).json({ error: "avatar_upload_failed" });
      return;
    }
    res.json({ ok: true, mmUserId });
  }));

  router.post("/mattermost/lookup", asyncRoute(async (req, res) => {
    if (!isPlainObject(req.body)) {
      res.status(400).json({ error: "invalid_lookup_input" });
      return;
    }
    await handleMattermostLookup(mm(), req.body, res);
  }));
}

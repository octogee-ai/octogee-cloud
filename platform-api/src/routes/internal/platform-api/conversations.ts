import type { Router } from "express";
import { authorizeChannel as defaultAuthorizeChannel } from "@octogee/core/channels/channel-session-authorization";
import { ChannelSessionMattermostError } from "@octogee/core/channels/channel-session-model-control";
import { isValidUsername } from "@octogee/shared/types/identity";
import {
  asyncRoute,
  ERR_FORBIDDEN,
  ERR_NOT_FOUND,
  isPlainObject,
  isSafeUid,
  isValidMmId,
  type PlatformStateApiDeps,
} from "./shared.js";

interface AuthorizeConversationInput {
  readonly uid: string;
  readonly channelId: string;
  readonly workspaceSlug?: string;
  readonly includeDefaultAgentConversation?: boolean;
  readonly requireActiveLedger?: boolean;
}

function parseAuthorizeInput(body: unknown): AuthorizeConversationInput | null {
  if (!isPlainObject(body)) return null;
  if (!isSafeUid(body.uid) || !isValidMmId(body.channelId)) return null;
  let workspaceSlug: string | undefined;
  if (body.workspaceSlug !== undefined && body.workspaceSlug !== null) {
    if (!isValidUsername(body.workspaceSlug)) return null;
    workspaceSlug = body.workspaceSlug;
  }
  if (
    body.includeDefaultAgentConversation !== undefined
    && typeof body.includeDefaultAgentConversation !== "boolean"
  ) {
    return null;
  }
  if (body.requireActiveLedger !== undefined && typeof body.requireActiveLedger !== "boolean") {
    return null;
  }
  return {
    uid: body.uid,
    channelId: body.channelId,
    ...(workspaceSlug !== undefined ? { workspaceSlug } : {}),
    ...(body.includeDefaultAgentConversation !== undefined
      ? { includeDefaultAgentConversation: body.includeDefaultAgentConversation }
      : {}),
    ...(body.requireActiveLedger !== undefined
      ? { requireActiveLedger: body.requireActiveLedger }
      : {}),
  };
}

function peerKindForChannelType(channelType: string): "group" | "direct" | "channel" {
  if (channelType === "P") return "group";
  if (channelType === "D") return "direct";
  return "channel";
}

type ChannelLookupResult =
  | { ok: true; channelType: string }
  | { ok: false; status: 403 | 404; error: string };

async function fetchVerifiedMattermostChannel(
  getJson: (segments: readonly string[]) => Promise<unknown>,
  channelId: string,
): Promise<ChannelLookupResult> {
  let rawChannel: unknown;
  try {
    rawChannel = await getJson(["channels", channelId]);
  } catch (error) {
    if (error instanceof ChannelSessionMattermostError && error.status === 403) {
      return { ok: false, status: 403, error: ERR_FORBIDDEN };
    }
    if (error instanceof ChannelSessionMattermostError && error.status === 404) {
      return { ok: false, status: 404, error: ERR_NOT_FOUND };
    }
    throw error;
  }
  if (
    !isPlainObject(rawChannel)
    || rawChannel.id !== channelId
    || typeof rawChannel.type !== "string"
    || rawChannel.delete_at !== 0
  ) {
    return { ok: false, status: 404, error: "channel_deleted" };
  }
  return { ok: true, channelType: rawChannel.type };
}

export function mountPlatformConversationRoutes(router: Router, deps: PlatformStateApiDeps): void {
  router.post("/conversations/authorize", asyncRoute(async (req, res) => {
    const input = parseAuthorizeInput(req.body);
    if (!input) {
      res.status(400).json({ error: "invalid_conversation_authorize_input" });
      return;
    }

    const authorize = deps.authorizeChannel ?? defaultAuthorizeChannel;
    const access = await authorize(input.uid, input.channelId, input.workspaceSlug, {
      ...(input.includeDefaultAgentConversation !== undefined
        ? { includeDefaultAgentConversation: input.includeDefaultAgentConversation }
        : {}),
      ...(input.requireActiveLedger !== undefined
        ? { requireActiveLedger: input.requireActiveLedger }
        : {}),
    });

    if (!access) {
      res.status(404).json({ error: ERR_NOT_FOUND, authorized: false });
      return;
    }
    if (access.forbidden) {
      res.status(403).json({ error: ERR_FORBIDDEN, authorized: false });
      return;
    }

    const channel = await fetchVerifiedMattermostChannel(
      (segments) => access.client.getJson(segments),
      input.channelId,
    );
    if (!channel.ok) {
      res.status(channel.status).json({ error: channel.error, authorized: false });
      return;
    }

    res.json({
      authorized: true,
      ownerUid: access.target.ownerUid,
      workspaceSlug: access.target.workspaceSlug,
      projectId: access.target.projectId ?? null,
      agentId: access.target.agentId,
      agentMmUserId: access.target.agentMmUserId,
      callerMmUserId: access.callerMmUserId,
      channelId: input.channelId,
      channelType: channel.channelType,
      peerKind: peerKindForChannelType(channel.channelType),
    });
  }));
}

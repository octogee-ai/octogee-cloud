import { authenticatedRequestLimit, authenticationFailureLimit } from "../middleware/authenticated-request-limit.js";
import { logger } from "@octogee/core/http/logging";
import { Router, type Request, type Response } from "express";
import type { PlatformStateRepositories } from "@octogee/core/platform-state";
import { requireActiveAccount, requireAuthenticatedUid } from "@octogee/core/http/auth";
import { forwardMmRest } from "../chat-proxy/mm-proxy/rest.js";
import type { ChatPostCreatedEvent, ProductEventEmitter } from "../lib/product-event-emitter.js";
import type { CreatedPostObserver, ProductNotifications } from "../lib/user-notifications.js";

const MM_INTERNAL_URL = process.env.MM_INTERNAL_URL || "";

const API_PUBLIC_URL = process.env.API_PUBLIC_URL || "";

interface CachedMmCreds {
  mmToken: string;
  mmUserId: string;
  expiresAt: number;
}

export const mmCredsCache = new Map<string, CachedMmCreds>();
const MM_CREDS_CACHE_TTL = 5 * 60 * 1000;

export const MM_CREDS_CACHE_MAX = 5000;

export function setMmCredsCache(uid: string, entry: CachedMmCreds): void {
  if (mmCredsCache.size >= MM_CREDS_CACHE_MAX && !mmCredsCache.has(uid)) {
    const now = Date.now();
    for (const [k, v] of mmCredsCache) {
      if (v.expiresAt <= now) mmCredsCache.delete(k);
    }
    while (mmCredsCache.size >= MM_CREDS_CACHE_MAX) {
      const oldest = mmCredsCache.keys().next().value;
      if (oldest === undefined) break;
      mmCredsCache.delete(oldest);
    }
  }
  mmCredsCache.set(uid, entry);
}

type GetMmCredsResult =
  | { ok: true; mmToken: string; mmUserId: string }
  | { ok: false; reason: "not-provisioned" }
  | { ok: false; reason: "lookup-error" };

type MattermostCredentialStore = Pick<PlatformStateRepositories, "users" | "secrets">;

async function getMmCreds(store: MattermostCredentialStore, uid: string): Promise<GetMmCredsResult> {
  const cached = mmCredsCache.get(uid);
  if (cached) {
    if (cached.expiresAt > Date.now()) {
      return { ok: true, mmToken: cached.mmToken, mmUserId: cached.mmUserId };
    }
    mmCredsCache.delete(uid);
  }

  try {
    const [user, secret] = await Promise.all([
      store.users.records.get(uid),
      store.secrets.get(uid, "mattermost"),
    ]);

    const mmUserId = user?.mattermostUserId;
    const mmToken = secret?.kind === "builder-mattermost" ? secret.personalToken : null;

    if (!mmUserId || !mmToken) return { ok: false, reason: "not-provisioned" };

    setMmCredsCache(uid, {
      mmToken,
      mmUserId,
      expiresAt: Date.now() + MM_CREDS_CACHE_TTL,
    });

    return { ok: true, mmToken, mmUserId };
  } catch (e) {
    logger.error(
      `[mm-proxy] failed to load MM creds for ${uid}: ${e instanceof Error ? e.message : String(e)}`,
    );
    return { ok: false, reason: "lookup-error" };
  }
}

export function createMattermostMintRoutes(store: MattermostCredentialStore): Router {
  const router = Router();
  router.post("/", authenticationFailureLimit, requireAuthenticatedUid, authenticatedRequestLimit(60), requireActiveAccount, async (req: Request, res: Response) => {
    if (!API_PUBLIC_URL) {
      logger.error("[mm-proxy] API_PUBLIC_URL unset — refusing to mint with empty mmUrl");
      res.status(503).json({ error: "Chat service misconfigured" });
      return;
    }
    const uid = req.uid!;
    const result = await getMmCreds(store, uid);
    if (!result.ok) {
      if (result.reason === "lookup-error") {
        res.status(503).json({ error: "Credential lookup unavailable" });
        return;
      }
      res.status(502).json({ error: "Chat not provisioned" });
      return;
    }
    res.json({
      mmUrl: API_PUBLIC_URL,
      mmToken: result.mmToken,
      mmUserId: result.mmUserId,
    });
  });
  return router;
}

const MM_ID = "[a-z0-9]{26}";
const MM_USER_REF = `(?:me|${MM_ID})`;
const MM_USERNAME = "[a-z0-9._-]+";
const MM_ACTION_ID = "[A-Za-z0-9._-]+";
const MM_EMOJI_NAME = "[A-Za-z0-9_+-]+";

interface AllowedMmRoute {
  methods: ReadonlySet<string>;
  pattern: RegExp;
}

const ALLOWED_MM_REST_ROUTES: readonly AllowedMmRoute[] = [
  { methods: new Set(["GET"]), pattern: /^\/api\/v4\/users\/me$/ },
  { methods: new Set(["GET"]), pattern: /^\/api\/v4\/users\/me\/teams$/ },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/users/me/teams/${MM_ID}/channels$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/users/me/teams/${MM_ID}/channels/members$`) },
  { methods: new Set(["GET"]), pattern: /^\/api\/v4\/users\/me\/preferences$/ },
  { methods: new Set(["PUT"]), pattern: new RegExp(`^/api/v4/users/${MM_USER_REF}/preferences$`) },
  { methods: new Set(["POST"]), pattern: new RegExp(`^/api/v4/users/${MM_USER_REF}/preferences/delete$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/users/${MM_ID}$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/users/username/${MM_USERNAME}$`) },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/users\/ids$/ },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/users\/status\/ids$/ },
  { methods: new Set(["GET", "PUT"]), pattern: new RegExp(`^/api/v4/users/${MM_USER_REF}/status$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/users/${MM_USER_REF}/image$`) },
  { methods: new Set(["DELETE"]), pattern: new RegExp(`^/api/v4/users/${MM_USER_REF}/posts/${MM_ID}/reactions/${MM_EMOJI_NAME}$`) },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/channels\/direct$/ },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/channels/${MM_ID}/posts$`) },
  { methods: new Set(["GET", "DELETE"]), pattern: new RegExp(`^/api/v4/channels/${MM_ID}/members/${MM_USER_REF}$`) },
  { methods: new Set(["PUT"]), pattern: new RegExp(`^/api/v4/channels/${MM_ID}/members/${MM_USER_REF}/notify_props$`) },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/channels\/members\/me\/view$/ },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/posts$/ },
  { methods: new Set(["GET", "DELETE"]), pattern: new RegExp(`^/api/v4/posts/${MM_ID}$`) },
  { methods: new Set(["PUT"]), pattern: new RegExp(`^/api/v4/posts/${MM_ID}/patch$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/posts/${MM_ID}/thread$`) },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/posts/${MM_ID}/files/info$`) },
  { methods: new Set(["POST"]), pattern: new RegExp(`^/api/v4/posts/${MM_ID}/actions/${MM_ACTION_ID}$`) },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/files$/ },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/files/${MM_ID}(?:/(?:thumbnail|preview|info))?$`) },
  { methods: new Set(["POST"]), pattern: /^\/api\/v4\/reactions$/ },
  { methods: new Set(["GET"]), pattern: /^\/api\/v4\/emoji$/ },
  { methods: new Set(["GET"]), pattern: new RegExp(`^/api/v4/emoji/${MM_ID}/image$`) },
];

const UNSAFE_PATH_CHARS = /(?:\/\/|\\|\.\.|%2f|%2e|%5c|%00|#)/i;

export function isAllowedMmRestRequest(method: string | undefined, url: string | undefined): boolean {
  if (!method || !url) return false;
  const rawPath = url.split("?")[0] ?? "";
  if (!rawPath.startsWith("/api/v4/") || UNSAFE_PATH_CHARS.test(rawPath)) return false;
  let normalizedPath: string;
  try {
    normalizedPath = new URL(rawPath, "https://mattermost.local").pathname;
  } catch {
    return false;
  }
  if (normalizedPath !== rawPath) return false;
  const upperMethod = method.toUpperCase();
  return ALLOWED_MM_REST_ROUTES.some(
    (route) => route.methods.has(upperMethod) && route.pattern.test(normalizedPath),
  );
}

export function isCreatePostRequest(method: string | undefined, url: string | undefined): boolean {
  return method === "POST" && (url ?? "").split("?")[0] === "/api/v4/posts";
}

export function parseCreatedPostEvent(status: number, body: string): ChatPostCreatedEvent | null {
  if (status !== 201) return null;
  let parsed: unknown;
  try {
    parsed = JSON.parse(body);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return null;
  const record = parsed as Record<string, unknown>;
  if (
    typeof record.id !== "string" || !record.id
    || typeof record.channel_id !== "string" || !record.channel_id
    || typeof record.user_id !== "string" || !record.user_id
  ) {
    return null;
  }
  return {
    postId: record.id,
    channelId: record.channel_id,
    userId: record.user_id,
    ...(typeof record.message === "string" ? { message: record.message } : {}),
    ...(typeof record.type === "string" ? { type: record.type } : {}),
    ...(typeof record.root_id === "string" ? { rootId: record.root_id } : {}),
  };
}

export function createMmRestProxyHandler(
  store: Pick<PlatformStateRepositories, "users" | "workspaces">,
  notifications?: Pick<ProductNotifications, "createPostObserver">,
  productEventEmitter?: Pick<ProductEventEmitter, "chatPostsEnabled" | "emitChatPostCreated"> | null,
): (req: Request, res: Response) => void {
  let postObserver: CreatedPostObserver | null = null;
  const observer = (): CreatedPostObserver | null => {
    if (!notifications) return null;
    postObserver ??= notifications.createPostObserver(store);
    return postObserver;
  };
  return (req, res) => {
    if (!isAllowedMmRestRequest(req.method, req.url)) {
      logger.warn("[mm-proxy] blocked disallowed Mattermost REST route", {
        method: req.method,
        path: (req.url ?? "").split("?")[0],
      });
      res.status(403).json({ error: "Forbidden Mattermost API route" });
      return;
    }
    if (!MM_INTERNAL_URL) {
      logger.error("[mm-proxy] MM_INTERNAL_URL unset — cannot proxy MM REST");
      res.status(502).json({ error: "Chat service misconfigured" });
      return;
    }
    const authorization = req.headers.authorization;
    const emitChatPosts = Boolean(productEventEmitter?.chatPostsEnabled);
    const shouldCapture = notifications !== undefined || emitChatPosts;
    forwardMmRest(
      {
        mmInternalUrl: MM_INTERNAL_URL,
        log: (msg) => logger.warn(msg),
        captureResponse: (incoming) => shouldCapture && isCreatePostRequest(incoming.method, incoming.url),
        onCapturedResponse: (captured) => {
          void observer()?.handleCreatedPost({ ...captured, authorization });
          if (emitChatPosts && productEventEmitter) {
            const event = parseCreatedPostEvent(captured.status, captured.body);
            if (event) {
              try {
                productEventEmitter.emitChatPostCreated(event);
              } catch (err) {
                logger.warn("[mm-proxy] chat.post.created emit threw", {
                  postId: event.postId,
                  error: err instanceof Error ? err.message : String(err),
                });
              }
            }
          }
        },
      },
      req,
      res,
    );
  };
}

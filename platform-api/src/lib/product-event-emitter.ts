import * as crypto from "node:crypto";
import { logger } from "@octogee/core/http/logging";
import type { FundedBudgetInterruption } from "@octogee/core/model-broker/budget";
import type { FinalReplyNotification } from "@octogee/core/native-final-reply";
import {
  signVerifiedTenantHeaders,
} from "../middleware/internal-upstream-proxy.js";
import type { ConnectorDisconnected } from "./connector-disconnect.js";
import type { FinalReplyNotifier, UserNotification, UserNotifier } from "./user-notifications.js";
import type { ProvisionedUserReport } from "../routes/fleet-broker/index.js";

export const PRODUCT_EVENT_KINDS = [
  "user.provisioned",
  "budget.interrupted",
  "connector.disconnected",
  "notification",
  "chat.post.created",
] as const;

export type ProductEventKind = (typeof PRODUCT_EVENT_KINDS)[number];

export interface ChatPostCreatedEvent {
  readonly postId: string;
  readonly channelId: string;
  readonly userId: string;
  readonly message?: string;
  readonly type?: string;
  readonly rootId?: string;
}

export interface ProductEventEmitterOptions {
  webhookUrl: string;
  signingKey: string;
  includeChatPosts?: boolean;
  timeoutMs?: number;
  fetchImpl?: typeof fetch;
  nowSeconds?: () => number;
  generateEventId?: () => string;
  logError?: (message: string, meta?: Record<string, unknown>) => void;
}

export interface ProductEventEmitter {
  readonly chatPostsEnabled: boolean;
  emit(kind: ProductEventKind, payload: Record<string, unknown>): void;
  deliver(kind: ProductEventKind, payload: Record<string, unknown>): Promise<void>;
  onUserProvisioned(report: ProvisionedUserReport): Promise<void>;
  onBudgetInterruption(input: { uid: string; reason: FundedBudgetInterruption }): void;
  connectorDisconnected: ConnectorDisconnected;
  notifyUsers: UserNotifier;
  notifyFinalReply: FinalReplyNotifier;
  emitChatPostCreated(post: ChatPostCreatedEvent): void;
}

const DEFAULT_TIMEOUT_MS = 5_000;

function stripTrailingSlashes(value: string): string {
  let end = value.length;
  while (end > 0 && value.charCodeAt(end - 1) === 47) {
    end -= 1;
  }
  return value.slice(0, end);
}

function validateWebhookBaseUrl(raw: string): string {
  let parsed: URL;
  try {
    parsed = new URL(raw.trim());
  } catch {
    throw new Error(`Invalid PRODUCT_EVENTS_WEBHOOK_URL: ${raw}`);
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error(`PRODUCT_EVENTS_WEBHOOK_URL must use http or https: ${raw}`);
  }
  if (parsed.search || parsed.hash) {
    throw new Error(`PRODUCT_EVENTS_WEBHOOK_URL must not include query or hash: ${raw}`);
  }
  return stripTrailingSlashes(parsed.toString());
}

function extractEventId(payload: Record<string, unknown>, fallback: () => string): string {
  if (typeof payload.eventId === "string" && payload.eventId.trim().length > 0) {
    return payload.eventId.trim();
  }
  return fallback();
}

export function createProductEventEmitter(opts: ProductEventEmitterOptions): ProductEventEmitter {
  const baseUrl = validateWebhookBaseUrl(opts.webhookUrl);
  if (!opts.signingKey.trim()) {
    throw new Error("INTERNAL_PROXY_SIGNING_KEY is required when PRODUCT_EVENTS_WEBHOOK_URL is configured");
  }
  const signingKey = opts.signingKey;
  const timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  const fetchImpl = opts.fetchImpl ?? globalThis.fetch;
  const nowSeconds = opts.nowSeconds ?? (() => Math.floor(Date.now() / 1000));
  const generateEventId = opts.generateEventId ?? (() => crypto.randomUUID());
  const logError = opts.logError ?? ((msg: string, meta?: Record<string, unknown>) => logger.warn(msg, meta ?? {}));

  const deliver = async (kind: ProductEventKind, payload: Record<string, unknown>): Promise<void> => {
    const targetUrl = `${baseUrl}/internal/events/${encodeURIComponent(kind)}`;
    const parsedTarget = new URL(targetUrl);
    const signedPath = `${parsedTarget.pathname}${parsedTarget.search}`;
    const eventId = extractEventId(payload, generateEventId);
    const signedHeaders = signVerifiedTenantHeaders(
      {
        boundTenant: { kind: "platform", actor: "octogee-api" },
        method: "POST",
        path: signedPath,
        iat: nowSeconds(),
      },
      signingKey,
    );
    try {
      const response = await fetchImpl(targetUrl, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          "x-octogee-event-id": eventId,
          ...signedHeaders,
        },
        body: JSON.stringify(payload),
        signal: AbortSignal.timeout(timeoutMs),
      });
      if (!response.ok) {
        const body = (await response.text().catch(() => "")).slice(0, 200);
        logError("[product-event-emitter] webhook delivery failed", {
          kind,
          eventId,
          status: response.status,
          body,
        });
      }
    } catch (error) {
      logError("[product-event-emitter] webhook delivery error", {
        kind,
        eventId,
        error: error instanceof Error ? error.message : String(error),
      });
    }
  };

  const emit = (kind: ProductEventKind, payload: Record<string, unknown>): void => {
    void deliver(kind, payload);
  };

  const chatPostsEnabled = opts.includeChatPosts === true;

  return {
    chatPostsEnabled,
    emit,
    deliver,
    onUserProvisioned: async (report: ProvisionedUserReport): Promise<void> => {
      emit("user.provisioned", {
        uid: report.uid,
        slug: report.slug,
        mattermostUserId: report.mattermostUserId,
        first: report.first,
      });
    },
    onBudgetInterruption: (input: { uid: string; reason: FundedBudgetInterruption }): void => {
      emit("budget.interrupted", {
        uid: input.uid,
        reason: input.reason,
      });
    },
    connectorDisconnected: async (uid: string, connectorId: string): Promise<void> => {
      emit("connector.disconnected", { uid, connectorId });
    },
    notifyUsers: async (notification: UserNotification, targetUserIds: string[]) => {
      emit("notification", {
        eventId: notification.eventId,
        kind: "user",
        notification,
        targetUserIds,
      });
      return { failed: [] };
    },
    notifyFinalReply: async (signal: FinalReplyNotification, uid: string): Promise<void> => {
      emit("notification", {
        kind: "final-reply",
        uid,
        signal,
      });
    },
    emitChatPostCreated: (post: ChatPostCreatedEvent): void => {
      if (!chatPostsEnabled) return;
      emit("chat.post.created", {
        postId: post.postId,
        channelId: post.channelId,
        userId: post.userId,
        ...(post.message !== undefined ? { message: post.message } : {}),
        ...(post.type !== undefined ? { type: post.type } : {}),
        ...(post.rootId !== undefined ? { rootId: post.rootId } : {}),
      });
    },
  };
}

export function productEventEmitterFromEnv(
  env: NodeJS.ProcessEnv = process.env,
  overrides: Partial<Omit<ProductEventEmitterOptions, "webhookUrl" | "signingKey">> = {},
): ProductEventEmitter | null {
  const webhookUrl = env.PRODUCT_EVENTS_WEBHOOK_URL?.trim();
  if (!webhookUrl) return null;
  const includeChatPosts = env.PRODUCT_EVENTS_INCLUDE_CHAT_POSTS?.trim().toLowerCase() === "true";
  return createProductEventEmitter({
    webhookUrl,
    signingKey: env.INTERNAL_PROXY_SIGNING_KEY ?? "",
    includeChatPosts,
    ...overrides,
  });
}

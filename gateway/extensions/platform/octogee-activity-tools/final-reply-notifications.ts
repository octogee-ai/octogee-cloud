import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import type { createEdgeRelayClient } from "./edge-relay-client.js";

const REGISTRATION_MODES = ["full", "discovery", "tool-discovery", "setup-only", "setup-runtime", "cli-metadata"] as const;
const SKIPPED_MODES = new Set<string>(["discovery", "tool-discovery", "setup-only", "cli-metadata"]);
const MAX_PENDING_REPLIES = 256;

interface PendingTurnReply {
  accountId: string;
  sessionKey: string;
  to: string;
  messageId: string;
  runId: string;
}

function registrationMode(value: unknown): string {
  return REGISTRATION_MODES.find(mode => mode === value) ?? (value === undefined ? "unspecified" : "unknown");
}

function legacyFinalReplyFlag(event: unknown): unknown {
  return event !== null && typeof event === "object"
    ? (event as { isFinalReply?: unknown }).isFinalReply
    : undefined;
}

function replyClassification(value: unknown, hasRunId: boolean) {
  if (value === true) return "final";
  if (value === false) return "nonfinal";
  return hasRunId ? "turn_delivery" : "unclassified";
}

function replyDecision(input: {
  success: boolean;
  classification: ReturnType<typeof replyClassification>;
  hasBinding: boolean;
  matchingBinding: boolean;
}): string {
  if (!input.success) return "ignored_delivery";
  if (input.classification === "unclassified") return "ignored_unclassified";
  if (input.classification === "nonfinal") return "ignored_nonfinal";
  if (!input.hasBinding) return "missing_binding";
  if (!input.matchingBinding) return "binding_mismatch";
  if (input.classification === "turn_delivery") return "pending_turn_end";
  return "relay_started";
}

function relayFailure(error: unknown) {
  const status = error instanceof Error ? /^reply relay returned ([1-5]\d{2})$/u.exec(error.message)?.[1] : undefined;
  return status
    ? { phase: "relay", result: "failed", code: "relay_http", status: Number(status) }
    : { phase: "relay", result: "failed", code: "relay_failed" };
}

function recordPendingReply(pending: Map<string, PendingTurnReply>, reply: PendingTurnReply): void {
  pending.delete(reply.sessionKey);
  if (pending.size >= MAX_PENDING_REPLIES) {
    const oldest = pending.keys().next().value;
    if (oldest !== undefined) pending.delete(oldest);
  }
  pending.set(reply.sessionKey, reply);
}

function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.length > 0 ? value : undefined;
}

function evaluateSentDelivery(
  event: { to: string; success: boolean; messageId?: string; sessionKey?: string; runId?: string },
  context: { accountId?: string; conversationId?: string; sessionKey?: string },
) {
  const runId = nonEmptyString(event.runId);
  const classification = replyClassification(legacyFinalReplyFlag(event), runId !== undefined);
  const sessionKey = event.sessionKey ?? context.sessionKey;
  const sessionMatches = !(event.sessionKey && context.sessionKey && event.sessionKey !== context.sessionKey);
  const conversationMatches = !(context.conversationId && context.conversationId !== event.to);
  const decision = replyDecision({
    success: event.success === true,
    classification,
    hasBinding: Boolean(sessionKey && context.accountId && event.messageId),
    matchingBinding: sessionMatches && conversationMatches,
  });
  return {
    runId,
    sessionKey,
    decision,
    record: {
      phase: "decision",
      deliverySucceeded: event.success === true,
      classification,
      hasAccountId: Boolean(context.accountId),
      hasSessionKey: Boolean(sessionKey),
      hasMessageId: Boolean(event.messageId),
      sessionMatches,
      conversationMatches,
      decision,
    },
  };
}

export function registerFinalReplyNotifications(
  api: Pick<OpenClawPluginApi, "on" | "logger" | "registrationMode">,
  createRelay: () => Pick<ReturnType<typeof createEdgeRelayClient>, "publishFinalReply">,
): void {
  const mode = registrationMode(api.registrationMode);
  const log = (record: Record<string, string | boolean>) => api.logger.info(`[final-reply] ${JSON.stringify(record)}`);
  if (SKIPPED_MODES.has(mode)) {
    log({ phase: "registration", result: "skipped", mode });
    return;
  }
  const relay = createRelay();
  const pendingReplies = new Map<string, PendingTurnReply>();

  async function publishReply(reply: { accountId: string; sessionKey: string; to: string; messageId: string }) {
    try {
      await relay.publishFinalReply({
        schemaVersion: 1,
        accountId: reply.accountId,
        sessionKey: reply.sessionKey,
        to: reply.to,
        messageId: reply.messageId,
      });
      log({ phase: "relay", result: "accepted" });
    } catch (error) {
      api.logger.error(`[final-reply] ${JSON.stringify(relayFailure(error))}`);
    }
  }

  api.on("message_sent", async (event, context) => {
    if (context.channelId !== "mattermost") return;
    const evaluated = evaluateSentDelivery(event, context);
    log(evaluated.record);
    const { sessionKey, decision, runId } = evaluated;
    if (!sessionKey || !context.accountId || !event.messageId) return;
    if (decision === "pending_turn_end" && runId) {
      recordPendingReply(pendingReplies, {
        accountId: context.accountId,
        sessionKey,
        to: event.to,
        messageId: event.messageId,
        runId,
      });
      return;
    }
    if (decision !== "relay_started") return;
    pendingReplies.delete(sessionKey);
    await publishReply({ accountId: context.accountId, sessionKey, to: event.to, messageId: event.messageId });
  });

  api.on("agent_end", async (event, context) => {
    const sessionKey = context.sessionKey;
    if (!sessionKey) return;
    const pending = pendingReplies.get(sessionKey);
    if (!pending) return;
    pendingReplies.delete(sessionKey);
    if (event.success !== true) return;
    if (context.runId && context.runId !== pending.runId) return;
    log({
      phase: "decision",
      deliverySucceeded: true,
      classification: "final",
      hasAccountId: true,
      hasSessionKey: true,
      hasMessageId: true,
      sessionMatches: true,
      conversationMatches: true,
      decision: "relay_started",
    });
    await publishReply(pending);
  });

  log({ phase: "registration", result: "registered", mode });
}

import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import type { createEdgeRelayClient } from "./edge-relay-client.js";

const REGISTRATION_MODES = ["full", "discovery", "tool-discovery", "setup-only", "setup-runtime", "cli-metadata"] as const;
const SKIPPED_MODES = new Set<string>(["discovery", "tool-discovery", "setup-only", "cli-metadata"]);
const MAX_COMPLETED_RUNS = 256;

function registrationMode(value: unknown): string {
  return REGISTRATION_MODES.find(mode => mode === value) ?? (value === undefined ? "unspecified" : "unknown");
}

function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.length > 0 ? value : undefined;
}

function runKey(sessionKey: string, runId: string): string {
  return `${sessionKey}\0${runId}`;
}

function recordCompletedRun(completed: Map<string, true>, sessionKey: string, runId: string | undefined): void {
  const key = runKey(sessionKey, runId ?? "*");
  completed.delete(key);
  if (completed.size >= MAX_COMPLETED_RUNS) {
    const oldest = completed.keys().next().value;
    if (oldest !== undefined) completed.delete(oldest);
  }
  completed.set(key, true);
}

function clearCompletedRun(completed: Map<string, true>, sessionKey: string, runId: string | undefined): void {
  if (runId) completed.delete(runKey(sessionKey, runId));
  completed.delete(runKey(sessionKey, "*"));
}

function matchedCompletedRunKey(
  completed: Map<string, true>,
  sessionKey: string | undefined,
  runId: string | undefined,
): string | null {
  if (!sessionKey || !runId) return null;
  const exact = runKey(sessionKey, runId);
  if (completed.has(exact)) return exact;
  const wildcard = runKey(sessionKey, "*");
  return completed.has(wildcard) ? wildcard : null;
}

function replyClassification(explicitFlag: unknown, runId: string | undefined, hasCompletedRun: boolean) {
  if (explicitFlag === true) return "final";
  if (explicitFlag === false) return "nonfinal";
  if (!runId) return "unclassified";
  return hasCompletedRun ? "final" : "nonfinal";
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
  return "relay_started";
}

function relayFailure(error: unknown) {
  const status = error instanceof Error ? /^reply relay returned ([1-5]\d{2})$/u.exec(error.message)?.[1] : undefined;
  return status
    ? { phase: "relay", result: "failed", code: "relay_http", status: Number(status) }
    : { phase: "relay", result: "failed", code: "relay_failed" };
}

function evaluateSentDelivery(
  event: { to: string; success: boolean; isFinalReply?: boolean; messageId?: string; sessionKey?: string; runId?: string },
  context: { accountId?: string; conversationId?: string; sessionKey?: string },
  completedRuns: Map<string, true>,
) {
  const runId = nonEmptyString(event.runId);
  const sessionKey = event.sessionKey ?? context.sessionKey;
  const completedKey = matchedCompletedRunKey(completedRuns, sessionKey, runId);
  const classification = replyClassification(event.isFinalReply, runId, completedKey !== null);
  const sessionMatches = !(event.sessionKey && context.sessionKey && event.sessionKey !== context.sessionKey);
  const conversationMatches = !(context.conversationId && context.conversationId !== event.to);
  const decision = replyDecision({
    success: event.success === true,
    classification,
    hasBinding: Boolean(sessionKey && context.accountId && event.messageId),
    matchingBinding: sessionMatches && conversationMatches,
  });
  return {
    sessionKey,
    completedKey,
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
  const completedRuns = new Map<string, true>();

  api.on("agent_end", (event, context) => {
    const sessionKey = nonEmptyString(context.sessionKey);
    if (!sessionKey) return;
    const runId = nonEmptyString(context.runId);
    if (event.success === true) {
      recordCompletedRun(completedRuns, sessionKey, runId);
    } else {
      clearCompletedRun(completedRuns, sessionKey, runId);
    }
  });

  api.on("message_sent", async (event, context) => {
    if (context.channelId !== "mattermost") return;
    const evaluated = evaluateSentDelivery(event, context, completedRuns);
    log(evaluated.record);
    const { sessionKey, completedKey, decision } = evaluated;
    if (decision !== "relay_started" || !sessionKey || !context.accountId || !event.messageId) return;
    if (completedKey !== null) completedRuns.delete(completedKey);
    try {
      await relay.publishFinalReply({
        schemaVersion: 1,
        accountId: context.accountId,
        sessionKey,
        to: event.to,
        messageId: event.messageId,
      });
      log({ phase: "relay", result: "accepted" });
    } catch (error) {
      api.logger.error(`[final-reply] ${JSON.stringify(relayFailure(error))}`);
    }
  });

  log({ phase: "registration", result: "registered", mode });
}

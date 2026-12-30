import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { SessionContextError, type SessionContextClient } from "./session-context-client.js";
import { createNativeTurnRelay, type RunContext } from "./native-turn.js";

const METHOD = "octogee.activity.channelRunOrigin";
const CHANNEL_SESSION = /^agent:[^:]+:mattermost:(?:channel|group):([a-z0-9]{26})$/u;
const MATTERMOST_USER = /^[a-z0-9]{26}$/u;
const TERMINAL = new Set(["end", "error", "abort"]);
const FINAL_STATUSES = new Set(["aborted", "cancelled", "canceled", "superseded", "timeout", "timed_out"]);
const FINAL_STOPS = new Set(["aborted", "restart", "superseded", "rpc", "stop", "timeout"]);

// OpenClaw can emit an error for an individual model attempt. Settled,
// cancelled or exhausted runs never enter its transient retry window.
function transientError(data: Record<string, unknown>) {
  return data.phase === "error" && data.executionSettled !== true &&
    data.fallbackExhaustedFailure !== true && data.aborted !== true && !data.timeoutPhase &&
    !FINAL_STATUSES.has(String(data.status).toLowerCase()) && !FINAL_STOPS.has(String(data.stopReason)) &&
    data.livenessState !== "blocked" && data.livenessState !== "abandoned";
}

function validRunId(runId: unknown): runId is string {
  return typeof runId === "string" && runId.length > 0 && runId.length <= 256;
}

function parseRunInput(params: Record<string, unknown>) {
  const { sessionKey, runId, senderId, mode } = params;
  if (typeof sessionKey !== "string" || !validRunId(runId) ||
    typeof senderId !== "string" || !MATTERMOST_USER.test(senderId) || (mode !== "queue" && mode !== "steer")) {
    return null;
  }
  const channelId = CHANNEL_SESSION.exec(sessionKey)?.[1];
  return channelId ? { sessionKey, channelId, runId, senderId, mode } : null;
}

export function registerChannelRunOrigin(
  api: Pick<OpenClawPluginApi, "registrationMode" | "registerService" | "registerGatewayMethod"> & {
    runtime: Pick<OpenClawPluginApi["runtime"], "events">;
    logger?: { error?: (message: string) => void };
  },
  sessionContext: Pick<SessionContextClient, "readRunControl">,
) {
  if (api.registrationMode && api.registrationMode !== "full" && api.registrationMode !== "setup-runtime") return;
  const origins = new Map<string, Map<string, string>>();
  function forgetOrigin(runId: string, sessionKey: string) {
    const session = origins.get(sessionKey);
    session?.delete(runId);
    if (session?.size === 0) origins.delete(sessionKey);
  }
  const turns = createNativeTurnRelay(forgetOrigin, api.logger);
  let stopped = false;
  // An abort may arrive while the broker is still verifying this very hook.
  const pending = new Set<Pick<RunContext, "runId" | "sessionKey">>();
  function cancelPending(runId: string, sessionKey?: string) {
    for (const check of pending) {
      if (check.runId === runId && (!sessionKey || sessionKey === check.sessionKey)) pending.delete(check);
    }
  }

  let unsubscribe: (() => void) | undefined;
  api.registerService({
    id: "octogee-channel-run-origin",
    start() {
      stopped = false;
      unsubscribe = api.runtime.events.onAgentEvent(({ runId, sessionKey, stream, data }) => {
        if (stream !== "lifecycle" || typeof data.phase !== "string" || !TERMINAL.has(data.phase)) {
          turns.touch(runId, sessionKey, stream === "lifecycle" && data.phase === "start");
          return;
        }
        cancelPending(runId, sessionKey);
        if (transientError(data) && turns.deferError(runId, sessionKey)) return;
        void turns.finish(runId, sessionKey);
        if (sessionKey) forgetOrigin(runId, sessionKey);
      });
    },
    stop() {
      stopped = true;
      unsubscribe?.();
      pending.clear();
      origins.clear();
      return turns.stop();
    },
  });

  api.registerGatewayMethod(METHOD, ({ params, respond }) => {
    const { sessionKey, runId } = params;
    if (typeof sessionKey !== "string" || !CHANNEL_SESSION.test(sessionKey) ||
      (runId !== undefined && !validRunId(runId))) {
      respond(false, undefined, { code: "INVALID_REQUEST", message: "A valid channel session and run are required" });
      return;
    }
    const runs = origins.get(sessionKey);
    const onlyRunId = runs?.size === 1 ? runs.keys().next().value : undefined;
    const selected = runId ?? onlyRunId;
    const starterMmUserId = selected ? runs?.get(selected) : undefined;
    respond(true, starterMmUserId ? { runId: selected, starterMmUserId } : { starterMmUserId: null });
  }, { scope: "operator.admin" });

  api.registerGatewayMethod("octogee.activity.authorizeChannelRunInput", async ({ client, params, respond }) => {
    if (client?.internal?.pluginRuntimeOwnerId !== "mattermost") {
      respond(false, undefined, { code: "INVALID_REQUEST", message: "Run input authorization is only available to the Mattermost connector" });
      return;
    }
    const input = parseRunInput(params);
    if (!input) {
      respond(false, undefined, { code: "INVALID_REQUEST", message: "A channel run, sender and action are required" });
      return;
    }
    const { sessionKey, channelId, senderId, runId, mode } = input;
    try {
      const scope = await sessionContext.readRunControl({ senderId, channelId });
      const allowed = scope.sessionKey === sessionKey &&
        (scope.isOwner || origins.get(sessionKey)?.get(runId) === senderId);
      respond(true, allowed
        ? { allowed: true, allowCollaborativeSteering: mode === "steer" && scope.isOwner }
        : { allowed: false });
    } catch (error) {
      if (error instanceof SessionContextError && error.code === "control-error") {
        respond(true, { allowed: false });
        return;
      }
      respond(false, undefined, { code: "UNAVAILABLE", message: "Could not verify channel run control" });
    }
  }, { scope: "operator.admin" });

  function record(ctx: RunContext, eventSenderId?: unknown) {
    if (stopped) return;
    const { runId, sessionKey } = ctx;
    // Event-only senders can identify the original run for channel control,
    // but cannot supply missing identity to a native turn.
    const senderId = ctx.senderId ?? eventSenderId;
    if (validRunId(runId) && typeof sessionKey === "string" && CHANNEL_SESSION.test(sessionKey)
      && typeof senderId === "string" && MATTERMOST_USER.test(senderId)) {
      const session = origins.get(sessionKey) ?? new Map<string, string>();
      if (!origins.has(sessionKey)) origins.set(sessionKey, session);
      if (!session.has(runId)) session.set(runId, senderId);
    }
  }

  return (ctx: RunContext, deadline: number, eventSenderId?: unknown) => {
    const check = { runId: ctx.runId, sessionKey: ctx.sessionKey };
    if (!stopped) pending.add(check);
    return {
      verified() {
        if (!pending.delete(check)) return;
        record(ctx, eventSenderId);
        return turns.start(ctx, deadline);
      },
      release() { pending.delete(check); },
    };
  };
}

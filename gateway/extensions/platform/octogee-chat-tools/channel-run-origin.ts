import type { OpenClawPluginApi } from "openclaw/plugin-sdk/core";
import { SessionContextError, type SessionContextClient } from "./session-context-client.js";
import { createNativeTurn, type RunContext } from "./native-turn.js";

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

// OpenClaw can reuse a run across attempts, including a model failover.
// Mirrors its AGENT_RUN_TERMINAL_RETRY_GRACE_MS.
const ERROR_GRACE_MS = 15_000;
// No SDK liveness query is available. Keep starter control through silent
// tools, but release abandoned records after a day without any run activity.
const ORIGIN_IDLE_MS = 24 * 60 * 60_000;
const MAX_RUNS = 1024;
const RECENT_TERMINALS = 4 * MAX_RUNS;

interface ChannelRun {
  sessionKey: string;
  starter: string;
  idle: NodeJS.Timeout;
  turn?: ReturnType<typeof createNativeTurn>;
  grace?: NodeJS.Timeout;
}

function sameRun(run: ChannelRun, ctx: RunContext, starter: string) {
  return run.sessionKey === ctx.sessionKey && run.starter === starter && (!run.turn || run.turn.matches(ctx));
}

function resume(run: ChannelRun) {
  clearTimeout(run.grace);
  run.grace = undefined;
}

interface PendingCheck {
  runId: unknown;
  sessionKey: unknown;
  grace?: NodeJS.Timeout;
}

function trackRuns(logger?: { error?: (message: string) => void }) {
  // The SDK routes events by global run ID and can omit the session key.
  // Never admit a conflicting session for the same run.
  const live = new Map<string, ChannelRun>();
  const closing = new Map<string, Promise<void>>();
  const closed = new Set<string>();
  const pending = new Set<PendingCheck>();
  // Overflow rows can only suppress implicit attribution. They never provide
  // a sender or a grant. Even this index is bounded under sustained overload.
  const omitted = new Map<string, string>();
  let saturated = false;

  function atCapacity(runId: string, sessionKey: string) {
    if (omitted.has(runId)) return true;
    if (live.size + closing.size < MAX_RUNS) return false;
    if (CHANNEL_SESSION.test(sessionKey)) {
      if (omitted.size < MAX_RUNS) omitted.set(runId, sessionKey);
      else saturated = true;
    }
    return true;
  }

  function cancelPending(runId: string, sessionKey?: string, graceOnly = false) {
    const before = pending.size;
    for (const check of pending) {
      if (check.runId !== runId || (sessionKey && sessionKey !== check.sessionKey)) continue;
      if (graceOnly && !check.grace) continue;
      clearTimeout(check.grace);
      pending.delete(check);
    }
    return pending.size !== before;
  }

  function finish(runId: string, sessionKey?: string) {
    const run = live.get(runId);
    if (run && sessionKey && run.sessionKey !== sessionKey) return;
    const cancelled = cancelPending(runId, sessionKey);
    const skipped = omitted.get(runId);
    if (skipped && sessionKey && skipped !== sessionKey) return;
    if (!run && !cancelled && !skipped) return;
    omitted.delete(runId);
    // Block late hooks before removing the starter, including while Edge is
    // still acknowledging revocation. Edge retains its own one-time receipt.
    closed.add(runId);
    if (closed.size > RECENT_TERMINALS) closed.delete(closed.keys().next().value!);
    if (!run) return;
    live.delete(runId);
    clearTimeout(run.idle);
    clearTimeout(run.grace);
    const done = run.turn?.finish();
    if (done) closing.set(runId, done.finally(() => closing.delete(runId)));
  }

  function deferError(runId: string, sessionKey: string | undefined, run?: ChannelRun) {
    if (run) {
      cancelPending(runId, sessionKey);
      run.turn?.pause();
      run.grace ??= setTimeout(() => finish(runId, sessionKey), ERROR_GRACE_MS).unref();
      return;
    }
    deferPending(runId, sessionKey, false);
  }

  function deferPending(runId: string, sessionKey: string | undefined, restarted: boolean) {
    // Restart retires the failed attempt's grace deadline, leaving a marker
    // for aborts until the new hook verifies. Never invalidate the new read.
    for (const check of pending) {
      if (check.runId !== runId || (sessionKey && sessionKey !== check.sessionKey)) continue;
      if (restarted && !check.grace) continue;
      clearTimeout(check.grace);
      const timeout = restarted ? ORIGIN_IDLE_MS : ERROR_GRACE_MS;
      check.grace = setTimeout(() => finish(runId, sessionKey), timeout).unref();
    }
  }

  function event(runId: string, sessionKey: string | undefined, stream: string, data: Record<string, unknown>) {
    const run = live.get(runId);
    if (run && sessionKey && run.sessionKey !== sessionKey) return;
    const phase = stream === "lifecycle" ? data.phase : undefined;
    if (typeof phase === "string" && TERMINAL.has(phase)) {
      return transientError(data) ? deferError(runId, sessionKey, run) : finish(runId, sessionKey);
    }
    if (!run) {
      if (phase === "start") deferPending(runId, sessionKey, true);
      return;
    }
    run.idle.refresh();
    if (phase === "start") resume(run);
    if (!run.grace) run.turn?.touch();
  }

  function verified(ctx: RunContext, deadline: number, eventSenderId?: unknown) {
    const { runId, sessionKey } = ctx;
    const starter = ctx.senderId ?? eventSenderId;
    if (!validRunId(runId) || typeof sessionKey !== "string" || typeof starter !== "string" ||
        !MATTERMOST_USER.test(starter) || closed.has(runId) || closing.has(runId)) return;
    let run = live.get(runId);
    if (run) {
      if (!sameRun(run, ctx, starter)) return;
      run.idle.refresh();
      resume(run);
      run.turn ??= createNativeTurn(ctx, logger);
    } else {
      if (atCapacity(runId, sessionKey)) return;
      // Event-only senders can identify the original run for channel control,
      // but cannot supply missing identity to a native turn.
      const turn = createNativeTurn(ctx, logger);
      if (!turn && !CHANNEL_SESSION.test(sessionKey)) return;
      const idle = setTimeout(() => finish(runId, sessionKey), ORIGIN_IDLE_MS).unref();
      run = { sessionKey, starter, idle, turn };
      cancelPending(runId, sessionKey, true);
      live.set(runId, run);
    }
    return run.turn?.start(deadline);
  }

  function origin(sessionKey: string, runId?: string) {
    if (runId) {
      const run = live.get(runId);
      return run?.sessionKey === sessionKey ? { runId, starterMmUserId: run.starter } : undefined;
    }
    if (saturated) return;
    for (const skipped of omitted.values()) if (skipped === sessionKey) return;
    let only;
    for (const [id, run] of live) {
      if (run.sessionKey !== sessionKey || run.grace) continue;
      if (only) return;
      only = { runId: id, starterMmUserId: run.starter };
    }
    return only;
  }

  return {
    origin,
    event,
    prepare(ctx: RunContext, deadline: number, eventSenderId?: unknown) {
      const check: PendingCheck = { runId: ctx.runId, sessionKey: ctx.sessionKey };
      if (pending.size < MAX_RUNS && validRunId(ctx.runId) && !closed.has(ctx.runId)) pending.add(check);
      return {
        verified() {
          if (!check.grace && pending.delete(check)) return verified(ctx, deadline, eventSenderId);
        },
        release() { if (!check.grace) pending.delete(check); },
      };
    },
    async stop() {
      for (const check of pending) clearTimeout(check.grace);
      pending.clear();
      omitted.clear();
      saturated = false;
      for (const runId of live.keys()) finish(runId);
      await Promise.all(closing.values());
    },
  };
}

export function registerChannelRunOrigin(
  api: Pick<OpenClawPluginApi, "registrationMode" | "registerService" | "registerGatewayMethod"> & {
    runtime: Pick<OpenClawPluginApi["runtime"], "events">;
    logger?: { error?: (message: string) => void };
  },
  sessionContext: Pick<SessionContextClient, "readRunControl">,
) {
  if (api.registrationMode && api.registrationMode !== "full" && api.registrationMode !== "setup-runtime") return;
  const runs = trackRuns(api.logger);
  let stopped = false;
  let unsubscribe: (() => void) | undefined;
  api.registerService({
    id: "octogee-channel-run-origin",
    start() {
      stopped = false;
      unsubscribe = api.runtime.events.onAgentEvent(({ runId, sessionKey, stream, data }) => {
        runs.event(runId, sessionKey, stream, data);
      });
    },
    stop() {
      stopped = true;
      unsubscribe?.();
      return runs.stop();
    },
  });

  api.registerGatewayMethod(METHOD, ({ params, respond }) => {
    const { sessionKey, runId } = params;
    if (typeof sessionKey !== "string" || !CHANNEL_SESSION.test(sessionKey) ||
      (runId !== undefined && !validRunId(runId))) {
      respond(false, undefined, { code: "INVALID_REQUEST", message: "A valid channel session and run are required" });
      return;
    }
    respond(true, runs.origin(sessionKey, runId) ?? { starterMmUserId: null });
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
        (scope.isOwner || runs.origin(sessionKey, runId)?.starterMmUserId === senderId);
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

  return (ctx: RunContext, deadline: number, eventSenderId?: unknown) =>
    stopped ? undefined : runs.prepare(ctx, deadline, eventSenderId);
}

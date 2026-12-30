const SESSION = /^agent:([^:]+):mattermost:(channel|group|direct):([a-z0-9]{26})(?::thread:([a-z0-9]{26}))?$/u;

export interface RunContext {
  agentId?: unknown;
  runId?: unknown;
  sessionKey?: unknown;
  messageProvider?: unknown;
  channel?: unknown;
  chatId?: unknown;
  senderId?: unknown;
  trigger?: unknown;
  channelContext?: unknown;
}

function mattermostId(value: unknown): value is string {
  return typeof value === "string" && /^[a-z0-9]{26}$/u.test(value);
}

function mattermostRun(ctx: RunContext) {
  const { sessionKey, runId, agentId, chatId, senderId, channelContext } = ctx;
  if (ctx.trigger !== "user" || ctx.messageProvider !== "mattermost" || ctx.channel !== "mattermost" ||
      typeof sessionKey !== "string" || typeof agentId !== "string" ||
      typeof runId !== "string" || !/^[!-~]{1,256}$/u.test(runId) || !mattermostId(chatId) || !mattermostId(senderId)) return;
  return { sessionKey, runId, agentId, chatId, senderId, channelContext };
}

// A channel session can contain multiple simultaneous roots and replies.
// Only the connector's own post metadata can identify this run's input.
function nativeTurn(ctx: RunContext) {
  const run = mattermostRun(ctx);
  if (!run) return;
  const { sessionKey, runId, agentId, chatId, senderId, channelContext } = run;
  const route = SESSION.exec(sessionKey);
  if (!route || route[1] !== agentId || route[3] !== (route[2] === "direct" ? senderId : chatId)) return;
  const chat = (channelContext as { chat?: Record<string, unknown> } | undefined)?.chat;
  if (chat?.id !== chatId || !mattermostId(chat.inputPostId) || !mattermostId(chat.rootPostId) ||
      (route[4] && route[4] !== chat.rootPostId)) return;
  return {
    schemaVersion: 1, agentId, runId, sessionKey, senderId, mainChannelId: chatId,
    mainRootPostId: chat.rootPostId, inputPostId: chat.inputPostId,
  };
}

function relayEndpoint() {
  const token = process.env.OCTOGEE_POD_RELAY_TOKEN?.trim() || process.env.OPENCLAW_GATEWAY_TOKEN?.trim();
  const origin = new URL(process.env.GATEWAY_EDGE_INTERNAL_URL ?? "");
  if (!token || origin.protocol !== "http:" || !["127.0.0.1", "localhost", "[::1]"].includes(origin.hostname) ||
      origin.username || origin.password || origin.pathname !== "/" || origin.search || origin.hash) {
    throw new Error("invalid gateway edge configuration");
  }
  return { token, origin };
}

type Turn = NonNullable<ReturnType<typeof nativeTurn>>;

// Match Edge's default idle window. Refresh on run activity so long-running
// work stays eligible, but a lost terminal event cannot leak a slot forever.
const IDLE_MS = 15 * 60_000;
const TOUCH_INTERVAL_MS = IDLE_MS / 3;
// Mirrors OpenClaw's AGENT_RUN_TERMINAL_RETRY_GRACE_MS.
const ERROR_GRACE_MS = 15_000;

interface ActiveRun {
  turn: Turn;
  idle: NodeJS.Timeout;
  lastContact: number;
  renewal?: NodeJS.Timeout;
  retryGrace?: NodeJS.Timeout;
  started: Promise<void>;
  finished?: Promise<void>;
}

export function createNativeTurnRelay(
  forgetOrigin: (runId: string, sessionKey: string) => void,
  logger?: { error?: (message: string) => void },
) {
  const active = new Map<string, ActiveRun>();

  async function send(turn: Turn, phase: "started" | "finished" | "touch", timeoutMs: number) {
    try {
      const { token, origin } = relayEndpoint();
      const response = await fetch(`${origin.origin}/internal/openclaw/activity/v1/native-turn`, {
        method: "POST", redirect: "error", keepalive: false,
        headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
        body: JSON.stringify({ ...turn, phase }),
        signal: AbortSignal.timeout(timeoutMs),
      });
      if (response.status !== 204) throw new Error("edge rejected native turn");
      return true;
    } catch {
      // An unavailable capability must not disable unrelated chat. Edge
      // refuses protected tools unless it independently verified the post.
      logger?.error?.(`[chat-tools] native turn relay failed (${phase})`);
      return false;
    }
  }

  async function revoke(turn: Turn) {
    // Keep the same attestation for a lost revocation or acknowledgement.
    for (const delay of [0, 100, 400]) {
      if (delay) await new Promise(resolve => setTimeout(resolve, delay));
      if (await send(turn, "finished", 2_500)) return;
    }
  }

  function finish(runId: string, sessionKey?: string) {
    const run = active.get(runId);
    if (!run || (sessionKey && sessionKey !== run.turn.sessionKey)) return;
    if (run.finished) return run.finished;
    clearTimeout(run.idle);
    clearTimeout(run.retryGrace);
    clearTimeout(run.renewal);
    forgetOrigin(runId, run.turn.sessionKey);
    // The response may have been lost after Edge accepted the start.
    run.finished = run.started.then(() => revoke(run.turn))
      .finally(() => active.delete(runId));
    return run.finished;
  }

  function renew(run: ActiveRun) {
    run.renewal = undefined;
    if (run.finished || run.retryGrace) return;
    run.lastContact = performance.now();
    void send(run.turn, "touch", 2_500);
  }

  // Coalesce activity, including a trailing event before the next interval.
  // No heartbeat is sent for an idle run, and a touch can never create a grant.
  function touch(runId: string, sessionKey?: string, restart = false) {
    const run = active.get(runId);
    if (!run || run.finished || (sessionKey && sessionKey !== run.turn.sessionKey)) return;
    if (restart) {
      clearTimeout(run.retryGrace);
      run.retryGrace = undefined;
    }
    if (run.retryGrace) return;
    run.idle.refresh();
    const elapsed = performance.now() - run.lastContact;
    if (run.renewal || elapsed < 1_000) return;
    if (elapsed >= TOUCH_INTERVAL_MS) renew(run);
    else run.renewal = setTimeout(() => renew(run), TOUCH_INTERVAL_MS - elapsed).unref();
  }

  return {
    start(ctx: RunContext, deadline: number) {
      const turn = nativeTurn(ctx);
      if (!turn) return;
      const existing = active.get(turn.runId);
      if (existing) {
        if (existing.turn.inputPostId === turn.inputPostId && existing.turn.senderId === turn.senderId &&
            existing.turn.mainChannelId === turn.mainChannelId && existing.turn.mainRootPostId === turn.mainRootPostId) {
          touch(turn.runId, turn.sessionKey, true);
        }
        return existing.started;
      }
      const remaining = Math.floor(deadline - performance.now());
      if (remaining <= 0 || active.size >= 1024) return;
      const started = send(turn, "started", remaining).then(() => undefined);
      const idle = setTimeout(() => { void finish(turn.runId); }, IDLE_MS);
      idle.unref();
      active.set(turn.runId, { turn, started, idle, lastContact: performance.now() });
      return started;
    },
    touch,
    deferError(runId: string, sessionKey?: string) {
      const run = active.get(runId);
      if (!run || run.finished || (sessionKey && sessionKey !== run.turn.sessionKey)) return false;
      run.retryGrace ??= setTimeout(() => { void finish(runId); }, ERROR_GRACE_MS).unref();
      return true;
    },
    finish,
    async stop() {
      await Promise.all([...active.keys()].map(id => finish(id)));
    },
  };
}

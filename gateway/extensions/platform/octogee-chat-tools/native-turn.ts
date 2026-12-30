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

// A channel session can contain multiple simultaneous roots and replies.
// Only the connector's own post metadata can identify this run's input.
function nativeTurn(ctx: RunContext) {
  const { sessionKey, runId, agentId, chatId, senderId, channelContext } = ctx;
  if (ctx.trigger !== "user" || ctx.messageProvider !== "mattermost" || ctx.channel !== "mattermost" ||
      typeof sessionKey !== "string" || typeof agentId !== "string" ||
      typeof runId !== "string" || !/^[!-~]{1,256}$/u.test(runId) || !mattermostId(chatId) || !mattermostId(senderId)) return;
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

type Turn = NonNullable<ReturnType<typeof nativeTurn>>;

// Match Edge's default idle window. Refresh on run activity so long-running
// work stays eligible, but a lost terminal event cannot leak a slot forever.
const IDLE_MS = 15 * 60_000;

export function createNativeTurnRelay(
  forgetOrigin: (runId: string, sessionKey: string) => void,
  logger?: { error?: (message: string) => void },
) {
  const active = new Map<string, {
    turn: Turn;
    idle: NodeJS.Timeout;
    started: Promise<void>;
    finished?: Promise<void>;
  }>();

  async function send(turn: Turn, phase: "started" | "finished", timeoutMs: number) {
    try {
      const token = process.env.OCTOGEE_POD_RELAY_TOKEN?.trim() || process.env.OPENCLAW_GATEWAY_TOKEN?.trim();
      const origin = new URL(process.env.GATEWAY_EDGE_INTERNAL_URL ?? "");
      if (!token || origin.protocol !== "http:" || !["127.0.0.1", "localhost", "[::1]"].includes(origin.hostname) ||
          origin.username || origin.password || origin.pathname !== "/" || origin.search || origin.hash) {
        throw new Error("invalid gateway edge configuration");
      }
      const response = await fetch(`${origin.origin}/internal/openclaw/activity/v1/native-turn`, {
        method: "POST", redirect: "error", keepalive: false,
        headers: { authorization: `Bearer ${token}`, "content-type": "application/json" },
        body: JSON.stringify({ ...turn, phase }),
        signal: AbortSignal.timeout(timeoutMs),
      });
      if (response.status !== 204) throw new Error("edge rejected native turn");
    } catch {
      // An unavailable capability must not disable unrelated chat. Edge
      // refuses protected tools unless it independently verified the post.
      logger?.error?.(`[chat-tools] native turn relay failed (${phase})`);
    }
  }

  function finish(runId: string, sessionKey?: string) {
    const run = active.get(runId);
    if (!run || (sessionKey && sessionKey !== run.turn.sessionKey)) return;
    if (run.finished) return run.finished;
    clearTimeout(run.idle);
    forgetOrigin(runId, run.turn.sessionKey);
    // The response may have been lost after Edge accepted the start.
    run.finished = run.started.then(() => send(run.turn, "finished", 2_500))
      .finally(() => active.delete(runId));
    return run.finished;
  }

  return {
    start(ctx: RunContext, deadline: number) {
      const turn = nativeTurn(ctx);
      if (!turn) return;
      const existing = active.get(turn.runId);
      if (existing) return existing.started;
      const remaining = Math.floor(deadline - performance.now());
      if (remaining <= 0 || active.size >= 1024) return;
      const started = send(turn, "started", remaining);
      const idle = setTimeout(() => { void finish(turn.runId); }, IDLE_MS);
      idle.unref();
      active.set(turn.runId, { turn, started, idle });
      return started;
    },
    touch(runId: string, sessionKey?: string) {
      const run = active.get(runId);
      if (run && !run.finished && (!sessionKey || sessionKey === run.turn.sessionKey)) run.idle.refresh();
    },
    finish,
    async stop() {
      await Promise.all([...active.keys()].map(id => finish(id)));
    },
  };
}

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
type Logger = { error?: (message: string) => void };

// Match Edge's default idle window. Only acknowledged contacts move the
// five-minute renewal window. Failed touches use a shorter backoff.
const IDLE_MS = 15 * 60_000;
const TOUCH_INTERVAL_MS = IDLE_MS / 3;
const TOUCH_RETRY_MS = 5_000;

async function send(turn: Turn, phase: "started" | "finished" | "touch", timeoutMs: number, logger?: Logger) {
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

function sameTurn(a: Turn, b: Turn | undefined) {
  return b?.sessionKey === a.sessionKey && b.runId === a.runId && b.senderId === a.senderId &&
    b.mainChannelId === a.mainChannelId && b.mainRootPostId === a.mainRootPostId && b.inputPostId === a.inputPostId;
}

// One verified run owns one immutable attestation. Its capability can expire
// during a long silent tool call without ending channel control for the run.
export function createNativeTurn(ctx: RunContext, logger?: Logger) {
  const attestation = nativeTurn(ctx);
  return attestation && relay(attestation, logger);
}

function relay(turn: Turn, logger?: Logger) {
  let startRequest: Promise<void> | undefined;
  let attempted = false;
  let finished: Promise<void> | undefined;
  let acknowledged: number | undefined;
  let renewal: NodeJS.Timeout | undefined;
  let renewing = false;
  let progressDuringRenewal = false;
  let retryAfter = 0;
  let paused = false;
  const idle = setTimeout(() => { void finish(); }, IDLE_MS).unref();

  async function revoke() {
    // A start acknowledgement may be lost after Edge recorded the grant.
    if (!attempted) return;
    await startRequest;
    for (const delay of [0, 100, 400]) {
      if (delay) await new Promise(resolve => setTimeout(resolve, delay));
      if (await send(turn, "finished", 2_500, logger)) return;
    }
  }

  function pause() {
    paused = true;
    progressDuringRenewal = false;
    clearTimeout(renewal);
    renewal = undefined;
  }

  function finish() {
    clearTimeout(idle);
    pause();
    finished ??= revoke();
    return finished;
  }

  // Local activity cannot extend the last lease confirmed by Edge.
  function acknowledge() {
    if (finished) return;
    acknowledged = performance.now();
    retryAfter = 0;
    idle.refresh();
  }

  async function renew(retry = false) {
    renewal = undefined;
    if (paused || renewing || acknowledged === undefined) return;
    renewing = true;
    progressDuringRenewal = false;
    if (await send(turn, "touch", 2_500, logger)) {
      acknowledge();
    } else {
      retryAfter = performance.now() + TOUCH_RETRY_MS;
      // A single retry covers brief outages even if the tool goes quiet.
      // Further attempts need new progress, and cannot revive an expired grant.
      if ((!retry || progressDuringRenewal) && !paused && retryAfter < acknowledged + IDLE_MS) {
        renewal = setTimeout(() => { void renew(true); }, TOUCH_RETRY_MS).unref();
      }
    }
    renewing = false;
  }

  // Schedule only on activity. A burst during backoff queues one retry.
  function touch() {
    if (finished) return;
    paused = false;
    if (renewing) {
      progressDuringRenewal = true;
      return;
    }
    if (renewal || acknowledged === undefined) return;
    const now = performance.now();
    if (now - acknowledged < 1_000) return;
    const due = Math.max(acknowledged + TOUCH_INTERVAL_MS, retryAfter);
    if (due <= now) void renew();
    else renewal = setTimeout(() => { void renew(); }, due - now).unref();
  }

  function start(deadline: number) {
    if (finished) return;
    if (acknowledged !== undefined) return touch();
    if (startRequest) return startRequest;
    const remaining = Math.floor(deadline - performance.now());
    if (remaining <= 0) return;
    attempted = true;
    startRequest = send(turn, "started", remaining, logger).then(ok => {
      if (ok) acknowledge();
      startRequest = undefined;
    });
    return startRequest;
  }

  return { start, touch, pause, finish, matches: (input: RunContext) => sameTurn(turn, nativeTurn(input)) };
}

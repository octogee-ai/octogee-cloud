import { describe, expect, it } from "vitest";
import {
  agentReply,
  observeActivity,
  fleetJson,
  gatewayReady,
  ledgerEvidence,
  parseArgs,
  run,
  timedLog,
  waitFor,
} from "../ops/kind-agent-round-trip.mjs";

const MODEL = "platform-openrouter/meta/muse-ember";
const PASSWORD = "one-time-chat-password";
const BOT = "bot-user-id";
const SENT_AT = 1_000_000;

interface Post { id: string; user_id: string; create_at: number; message: string; root_id?: string; type?: string; delete_at?: number }

function postList(...posts: Post[]) {
  return { order: posts.map(post => post.id), posts: Object.fromEntries(posts.map(post => [post.id, post])) };
}

function cluster(overrides: { gateways?: unknown[]; users?: unknown[]; replies?: Post[]; ledger?: unknown[]; activity?: boolean } = {}) {
  let now = SENT_AT - 60_000;
  const calls = { fleet: [] as string[][], sql: [] as Array<{ sql: string; variables: Record<string, string> }>, posts: [] as unknown[], signIn: [] as string[][] };
  const lines: string[] = [];
  let gateways = overrides.gateways ?? [];
  let users = overrides.users ?? [];
  const socket = {
    close() { lines.push("closed"); },
    onmessage: (_message: { data: string }) => {},
  };
  const deps = {
    platformApi: async () => ({ post: async (path: string, body: unknown) => {
      expect(path).toBe("/api/openclaw/ticket");
      expect(body).toEqual({ channelId: "channel-1" });
      return { sessionKey: KEY, gatewayId: "shared-a", wsTicket: "a".repeat(36) };
    } }),
    routerOrigin: async () => "http://127.0.0.1:1234",
    openSocket(url: string) {
      expect(url).toBe("ws://127.0.0.1:1234/g/shared-a/api/openclaw/ws/" + "a".repeat(36));
      queueMicrotask(() => send(socket, "activity.ready"));
      return socket;
    },
    log: (line: string) => lines.push(line),
    clock: { now: () => now, sleep: async (ms: number) => { now += ms; } },
    fleet: (args: string[]) => {
      calls.fleet.push(args);
      const [noun, verb] = args;
      if (noun === "gateway" && verb === "ls") return { gateways };
      if (noun === "gateway" && verb === "add") { gateways = [{ gatewayId: "shared-a", status: "ready", desiredRelease: 1, liveRelease: 1 }]; return {}; }
      if (noun === "user" && verb === "ls") return { users };
      if (noun === "user" && verb === "add") { users = [{ id: "uid-1", name: "lin", assignedGatewayId: null }]; return {}; }
      if (noun === "user" && verb === "assign") { users = [{ id: "uid-1", name: "lin", assignedGatewayId: "shared-a" }]; return {}; }
      if (noun === "user" && verb === "inspect") {
        return { user: { id: "uid-1", name: "lin", provisioningStatus: "complete", mountedGatewayId: "shared-a" } };
      }
      if (noun === "user" && verb === "issue-passwords") {
        return { dryRun: false, response: { chat: { username: "lin", password: PASSWORD }, git: { username: "ws-lin", password: "git" } } };
      }
      throw new Error(`unexpected fleet call ${args.join(" ")}`);
    },
    sql: (sql: string, variables: Record<string, string>) => {
      calls.sql.push({ sql, variables });
      if (sql.includes("model_broker_usage_events")) return (overrides.ledger ?? []).map(row => JSON.stringify(row)).join("\n");
      return "";
    },
    waitForGatewayPod: () => "",
    signIn: async (username: string, password: string) => {
      calls.signIn.push([username, password]);
      return {
        get: async (path: string) => {
          if (path === "/api/v4/users/username/lin-coach") return { id: BOT, username: "lin-coach" };
          if (path === "/api/v4/users/me/teams") return [{ id: "team-1" }];
          if (path === "/api/v4/teams/team-1/channels/name/lin-coach") return { id: "channel-1" };
          if (path === "/api/v4/posts/sent/thread") return postList(...(overrides.replies ?? []).filter(post => post.create_at <= now));
          if (path.startsWith("/api/v4/channels/channel-1/posts?since=")) {
            return postList(...(overrides.replies ?? []).filter(post => post.create_at <= now));
          }
          throw new Error(`unexpected GET ${path}`);
        },
        post: async (path: string, body: unknown) => {
          calls.posts.push({ path, body });
          if (overrides.activity !== false) emitRun(socket, {}, (body as { message: string }).message);
          now = SENT_AT;
          return { id: "sent", create_at: SENT_AT };
        },
      };
    },
  };
  return { deps, calls, lines };
}

const options = { fleet: "octogee-fleet", gateway: "shared-a", user: "lin", model: MODEL, replyTimeoutMs: 300_000, state: "/state/roundtrip" };
const reply: Post = { id: "reply", root_id: "sent", user_id: BOT, create_at: SENT_AT + 20_000, message: "I can hear you." };
const KEY = "agent:octogee-lin-coach:mattermost:group:channel-1";
type Sink = { onmessage: (message: { data: string }) => void };
function send(socket: Sink, event: string, fields = {}) {
  socket.onmessage({ data: JSON.stringify({ type: "event", event, payload: { sessionKey: KEY, ...fields } }) });
}
function emitRun(socket: Sink, end = {}, input = "sent", runId = "run") {
  send(socket, "agent", { runId, stream: "lifecycle", seq: 1, data: { phase: "start" } });
  send(socket, "session.message", { message: { role: "user", content: "Coach prompt " + input, __openclaw: { runId } } });
  send(socket, "agent", { runId, stream: "lifecycle", seq: 3, data: { phase: "end" }, ...end });
}

it("requires the selected conversation and an ordered, successful run for this exact prompt", () => {
  for (const bad of [{ runId: "other" }, { seq: 1 }, { sessionKey: KEY + ":thread:other" }, { data: { phase: "end", aborted: true } }]) {
    const socket = { onmessage: (_message: { data: string }) => {}, close() {} };
    const proof = observeActivity(socket, KEY);
    send(socket, "activity.ready", { sessionKey: "wrong" });
    expect(proof.ready()).toBe(false);
    send(socket, "activity.ready");
    emitRun(socket, {}, "sent", "before");
    proof.arm("sent");
    expect(proof.completed("sent")).toBe(false);
    emitRun(socket, bad);
    expect(proof.completed("sent")).toBe(false);
    emitRun(socket, {}, "sent", "after");
    expect(proof.completed("sent")).toBe(true);
  }
});

function sendPrompt(socket: Sink, content: string, sessionKey = KEY) {
  send(socket, "session.message", {
    sessionKey, messageId: "m1", messageSeq: 1,
    message: { role: "user", content, timestamp: SENT_AT, idempotencyKey: "channel-turn-1", __openclaw: { id: "m1", seq: 1 } },
  });
}

it.each([
  ["a channel prompt that carries no run ID", ["start", "prompt", "end"], true],
  ["a prompt persisted before the run starts", ["prompt", "start", "end"], true],
  ["a run that ended before the prompt", ["start", "end", "prompt"], false],
  ["a prompt in another conversation", ["start", "other-prompt", "end"], false],
] as const)("credits the run that ends after this prompt in the same conversation (%s)", (_, order, expected) => {
  const socket = { onmessage: (_message: { data: string }) => {}, close() {} };
  const proof = observeActivity(socket, KEY);
  send(socket, "activity.ready");
  proof.arm("fresh-reference");
  for (const step of order) {
    if (step === "start") send(socket, "agent", { runId: "run", stream: "lifecycle", seq: 1, data: { phase: "start" } });
    if (step === "end") send(socket, "agent", { runId: "run", stream: "lifecycle", seq: 2, data: { phase: "end" } });
    if (step === "prompt") sendPrompt(socket, "Coach prompt Reference fresh-reference");
    if (step === "other-prompt") sendPrompt(socket, "Coach prompt Reference fresh-reference", KEY + ":thread:" + "o".repeat(26));
  }
  expect(proof.completed("sent")).toBe(expected);
});

it.each([
  ["failed identified turn", "target", "error", false],
  ["failed ID-less turn", undefined, "error", false],
  ["overlapping ID-less turns", undefined, "open", false],
  ["different identified turn", "other", "open", false],
  ["identified successful turn during overlap", "second", "open", true],
] as const)("does not transfer a prompt across runs (%s)", (_, id, phase, expected) => {
  const socket = { onmessage: (_message: { data: string }) => {}, close() {} };
  const proof = observeActivity(socket, KEY);
  send(socket, "activity.ready");
  proof.arm("fresh-reference");
  const lifecycle = (runId: string, phase: string, seq: number) =>
    send(socket, "agent", { runId, stream: "lifecycle", seq, data: { phase } });
  lifecycle("target", "start", 1);
  if (phase === "open") lifecycle("second", "start", 1);
  send(socket, "session.message", {
    message: { role: "user", content: "Coach prompt fresh-reference", __openclaw: { runId: id } },
  });
  if (phase === "error") {
    lifecycle("target", "error", 2);
    lifecycle("second", "start", 1);
  }
  lifecycle("second", "end", 3);
  expect(proof.completed("sent")).toBe(expected);
});

it("does not credit a run already under way when the prompt was posted, and waits for the next one", () => {
  const socket = { onmessage: (_message: { data: string }) => {}, close() {} };
  const proof = observeActivity(socket, KEY);
  send(socket, "activity.ready");
  const lifecycle = (runId: string, seq: number, phase: string) =>
    send(socket, "agent", { runId, stream: "lifecycle", seq, data: { phase } });
  lifecycle("earlier", 1, "start");
  proof.arm("fresh-reference");
  lifecycle("earlier", 4, "start");
  sendPrompt(socket, "Coach prompt Reference fresh-reference");
  lifecycle("earlier", 6, "end");
  expect(proof.completed("sent")).toBe(false);
  lifecycle("run", 1, "start");
  lifecycle("run", 2, "end");
  expect(proof.completed("sent")).toBe(true);
});

it("rejects a completed run for another prompt", () => {
  const socket = { onmessage: (_message: { data: string }) => {}, close() {} };
  const proof = observeActivity(socket, KEY);
  send(socket, "activity.ready");
  proof.arm("matching-reference");
  emitRun(socket, {}, "unrelated");
  expect(proof.completed("sent")).toBe(false);
});

const ledgerRow = { provider: "openrouter", model: "meta/muse-ember", upstreamStatus: 200, totalTokens: 1200, costUsd: 0.0002 };

it("waits for Fleet to mark the requested release live even after the heartbeat is ready", () => {
  const ready = (liveRelease: number | null) => gatewayReady({
    gateways: [{ gatewayId: "shared-a", status: "ready", desiredRelease: 2, liveRelease }],
  }, "shared-a");
  expect(ready(null)).toBe(false);
  expect(ready(1)).toBe(false);
  expect(ready(2)).toBe(true);
});

describe("kind agent round trip", () => {
  it("pins the model, places the user, and passes on a reply that the broker recorded", async () => {
    const { deps, calls, lines } = cluster({ replies: [reply], ledger: [ledgerRow] });

    const result = await run(deps, options);

    expect(JSON.parse(calls.sql[0].variables.value)).toEqual({
      freeTierModelRef: MODEL,
      builderAgentModelRef: MODEL,
      builderAgentFallbackModelRef: null,
    });
    expect(calls.fleet).toContainEqual(["gateway", "add", "--id=shared-a", "--apply"]);
    expect(calls.fleet).toContainEqual(["user", "add", "lin", "--email=lin@example.com", "--apply"]);
    expect(calls.fleet).toContainEqual(["user", "assign", "lin", "--to=shared-a", "--apply"]);
    expect(calls.signIn).toEqual([["lin", PASSWORD]]);
    expect(calls.posts).toEqual([{ path: "/api/v4/posts", body: { channel_id: "channel-1", message: expect.any(String) } }]);
    expect(calls.sql[1].variables).toEqual({ owner: "uid-1", since: String(SENT_AT) });
    expect(result.reply.id).toBe("reply");
    expect(result.evidence).toMatchObject({ calls: 1, provider: "openrouter", model: "meta/muse-ember", totalTokens: 1200 });
    expect(lines.join("\n")).not.toContain(PASSWORD);
  });

  it("reuses a ready gateway and a user already placed on it", async () => {
    const { deps, calls } = cluster({
      gateways: [{ gatewayId: "shared-a", status: "ready", desiredRelease: 1, liveRelease: 1 }],
      users: [{ id: "uid-1", name: "lin", assignedGatewayId: "shared-a" }],
      replies: [reply],
      ledger: [ledgerRow],
    });

    await run(deps, options);

    expect(calls.fleet.map(args => args.slice(0, 2).join(" "))).not.toContain("gateway add");
    expect(calls.fleet.map(args => args.slice(0, 2).join(" "))).not.toContain("user add");
    expect(calls.fleet.map(args => args.slice(0, 2).join(" "))).not.toContain("user assign");
  });

  it("fails when Coach and billing work but Activity intake does not", async () => {
    const { deps, calls, lines } = cluster({ replies: [reply], ledger: [ledgerRow], activity: false });
    await expect(run(deps, options)).rejects.toThrow("native Activity start and completion");
    expect(lines.at(-1)).toBe("closed");
    expect(calls.posts).toHaveLength(1);
  });

  it("fails when the agent does not reply before the timeout", async () => {
    const { deps } = cluster({ replies: [], ledger: [ledgerRow] });

    await expect(run(deps, options)).rejects.toThrow(
      "Timed out after 300s waiting for a reply from lin-coach. A known OpenClaw bug can drop the first turn",
    );
  });

  it("fails on a reply the broker has no successful call to the pinned model for, such as an error notice", async () => {
    const notice = { ...reply, message: "⚠️ The AI service is having trouble. Please try again in a moment." };
    const { deps } = cluster({
      replies: [notice],
      ledger: [{ ...ledgerRow, model: "z-ai/glm-5.2" }, { ...ledgerRow, upstreamStatus: 503 }],
    });

    await expect(run(deps, options)).rejects.toThrow(
      "no successful call to openrouter/meta/muse-ember for the user (recorded: openrouter/z-ai/glm-5.2 HTTP 200, openrouter/meta/muse-ember HTTP 503)."
        + " lin-coach replied: \"⚠️ The AI service is having trouble. Please try again in a moment.\"",
    );
  });
});

it("detects short transitions early, caps polling and takes a final sample at the deadline", async () => {
  let now = 0;
  const samples: number[] = [];
  const clock = { now: () => now, sleep: async (delay: number) => { now += delay; } };
  await waitFor(() => {
    samples.push(now);
    return now === 9_500;
  }, { timeoutMs: 9_500, intervalMs: 3_000, label: "ready" }, clock);
  expect(samples).toEqual([0, 1_000, 3_000, 6_000, 9_000, 9_500]);
});

describe("timedLog", () => {
  it("stamps each line with the UTC time and the seconds since the line before it", () => {
    let now = Date.UTC(2026, 11, 10, 17, 55, 51);
    const lines: string[] = [];
    const log = timedLog("isolated-gateway", { now: () => now }, (line: string) => lines.push(line));

    log("Added user lin");
    now += 506_400;
    log("Gave lin project harbor");

    expect(lines).toEqual([
      "[isolated-gateway] 17:55:51Z +0s Added user lin",
      "[isolated-gateway] 18:04:17Z +506s Gave lin project harbor",
    ]);
  });
});

describe("agentReply", () => {
  it("takes the agent's earliest non-empty post after the prompt", () => {
    const posts = postList(
      { id: "mine", user_id: "user", create_at: SENT_AT, message: "hello" },
      { id: "before", user_id: BOT, create_at: SENT_AT - 1, message: "welcome" },
      { id: "system", user_id: BOT, create_at: SENT_AT + 1, message: "joined", type: "system_join_channel" },
      { id: "deleted", user_id: BOT, create_at: SENT_AT + 2, message: "gone", delete_at: SENT_AT + 3 },
      { id: "blank", user_id: BOT, create_at: SENT_AT + 4, message: "  " },
      { id: "later", user_id: BOT, create_at: SENT_AT + 9, message: "second" },
      { id: "first", user_id: BOT, create_at: SENT_AT + 5, message: "first" },
    );

    expect(agentReply(posts, { botUserId: BOT, after: SENT_AT })?.id).toBe("first");
    expect(agentReply(postList(reply), { botUserId: BOT, after: SENT_AT, prompt: "different" })).toBeNull();
    expect(agentReply(postList(), { botUserId: BOT, after: SENT_AT })).toBeNull();
  });
});

describe("ledgerEvidence", () => {
  it("accepts any successful call when no model is pinned", () => {
    expect(ledgerEvidence([{ ...ledgerRow, provider: "anthropic", model: "claude" }], null)).toMatchObject({ provider: "anthropic" });
  });
});

describe("parseArgs", () => {
  it("needs a state directory and a platform model ref", () => {
    expect(() => parseArgs([])).toThrow("--state is required");
    expect(() => parseArgs(["--state=/s", "--model=openrouter/meta/muse-ember"])).toThrow("--model needs a platform model ref");
    expect(parseArgs(["--state=/s", `--model=${MODEL}`, "--reply-timeout=60"])).toMatchObject({ model: MODEL, replyTimeoutMs: 60_000 });
  });
});

describe("fleetJson", () => {
  it("does not echo unparseable output, which can hold one-time passwords", () => {
    expect(() => fleetJson(["user", "issue-passwords", "lin", "--apply"], `chat password ${PASSWORD}`))
      .toThrow(/^octogee-fleet user issue-passwords lin printed output that is not JSON$/);
  });
});
